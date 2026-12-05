package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Runtime rate limits (MUL-9427 / LUOS-80). While a task runs or during
// proactive daemon probes, the daemon forwards each provider runtime's real
// quota state (window usage, reset timestamps, availability status, and
// hashed pool fingerprint) and the server publishes it with authoritative
// workspace shared-quota scope.

const (
	maxRateLimitBodyBytes  = 32 << 10
	maxRateLimitWindows    = 16
	maxRateLimitString     = 64
	maxRateLimitPercent    = 1000
	maxRateLimitWindowMins = 366 * 24 * 60
	// rateLimitClockSkew bounds how far in the future a daemon's observation
	// time may sit before it is pulled back to the server clock, so a fast
	// daemon clock cannot pin a snapshot no later report can replace.
	rateLimitClockSkew = 5 * time.Minute
)

var rateLimitWindowKinds = map[string]bool{
	"session":       true,
	"weekly":        true,
	"weekly_opus":   true,
	"weekly_sonnet": true,
	"other":         true,
}

var rateLimitStatuses = map[string]bool{
	"":         true,
	"allowed":  true,
	"warning":  true,
	"rejected": true,
}

var rateLimitAvailabilities = map[string]bool{
	"":            true,
	"available":   true,
	"unavailable": true,
}

// runtimeRateLimitSnapshot is the stored shape. Decoding into it drops any
// field this server does not know, so the column only holds what readers
// are built for.
type runtimeRateLimitSnapshot struct {
	PlanType          string                       `json:"plan_type,omitempty"`
	Status            string                       `json:"status,omitempty"`
	Windows           []runtimeRateLimitWindow     `json:"windows"`
	Credits           *runtimeRateLimitCredits     `json:"credits,omitempty"`
	Availability      string                       `json:"availability,omitempty"`
	UnavailableReason string                       `json:"unavailable_reason,omitempty"`
	Source            string                       `json:"source,omitempty"`
	PoolID            string                       `json:"pool_id,omitempty"`
	SharedScope       *runtimeRateLimitSharedScope `json:"shared_scope,omitempty"`
	ObservedAt        time.Time                    `json:"observed_at"`
}

type runtimeRateLimitSharedScope struct {
	PoolID     string   `json:"pool_id,omitempty"`
	Label      string   `json:"label"`
	RuntimeIDs []string `json:"runtime_ids"`
	AgentIDs   []string `json:"agent_ids"`
	AgentNames []string `json:"agent_names"`
}

type runtimeRateLimitWindow struct {
	Kind          string     `json:"kind"`
	UsedPercent   *float64   `json:"used_percent,omitempty"`
	WindowMinutes int64      `json:"window_minutes,omitempty"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
	Status        string     `json:"status,omitempty"`
}

type runtimeRateLimitCredits struct {
	HasCredits bool   `json:"has_credits"`
	Unlimited  bool   `json:"unlimited"`
	Balance    string `json:"balance,omitempty"`
}

// normalize validates a daemon report in place. Windows of a kind this server
// cannot label are dropped rather than rejected, so a newer daemon that learns
// a new window still reports the ones this server understands.
func (s *runtimeRateLimitSnapshot) normalize(now time.Time) bool {
	if s.ObservedAt.IsZero() || len(s.Windows) > maxRateLimitWindows {
		return false
	}
	if len(s.PlanType) > maxRateLimitString ||
		len(s.UnavailableReason) > maxRateLimitString ||
		len(s.Source) > maxRateLimitString ||
		len(s.PoolID) > maxRateLimitString ||
		!rateLimitStatuses[s.Status] ||
		!rateLimitAvailabilities[s.Availability] {
		return false
	}
	if s.Credits != nil && len(s.Credits.Balance) > maxRateLimitString {
		return false
	}
	// SharedScope is computed authoritatively on read from workspace bindings.
	s.SharedScope = nil
	if s.ObservedAt.After(now.Add(rateLimitClockSkew)) {
		s.ObservedAt = now
	}
	s.ObservedAt = s.ObservedAt.UTC()
	windows := make([]runtimeRateLimitWindow, 0, len(s.Windows))
	for _, w := range s.Windows {
		if !rateLimitWindowKinds[w.Kind] {
			continue
		}
		if !rateLimitStatuses[w.Status] || w.WindowMinutes < 0 || w.WindowMinutes > maxRateLimitWindowMins {
			return false
		}
		if w.UsedPercent != nil {
			v := *w.UsedPercent
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxRateLimitPercent {
				return false
			}
		}
		if w.ResetsAt != nil {
			reset := w.ResetsAt.UTC()
			w.ResetsAt = &reset
		}
		windows = append(windows, w)
	}
	s.Windows = windows
	if s.Availability == "unavailable" {
		// Never fabricate windows on an unavailable probe.
		s.Windows = []runtimeRateLimitWindow{}
	}
	return true
}

func decodeAndStoreRuntimeRateLimits(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	queries *db.Queries,
	runtimeID pgtype.UUID,
	workspaceID pgtype.UUID,
	logKey string,
	logVal string,
) {
	var req struct {
		RateLimits *runtimeRateLimitSnapshot `json:"rate_limits"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RateLimits == nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !req.RateLimits.normalize(time.Now()) {
		writeError(w, http.StatusBadRequest, "invalid rate limits")
		return
	}
	stored, err := json.Marshal(req.RateLimits)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode rate limits")
		return
	}
	if err := queries.UpsertRuntimeRateLimit(ctx, db.UpsertRuntimeRateLimitParams{
		RuntimeID:   runtimeID,
		WorkspaceID: workspaceID,
		Snapshot:    stored,
		ObservedAt:  pgtype.Timestamptz{Time: req.RateLimits.ObservedAt, Valid: true},
	}); err != nil {
		slog.Warn("store runtime rate limits failed", logKey, logVal, "runtime_id", uuidToString(runtimeID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to store rate limits")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ReportTaskRateLimits stores the rate-limit snapshot the daemon observed
// while running a task, as the latest state of that task's runtime.
func (h *Handler) ReportTaskRateLimits(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRateLimitBodyBytes)
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	if !task.RuntimeID.Valid {
		writeError(w, http.StatusConflict, "task has no runtime")
		return
	}
	decodeAndStoreRuntimeRateLimits(r.Context(), w, r, h.Queries, task.RuntimeID, parseUUID(workspaceID), "task_id", uuidToString(task.ID))
}

// ReportRuntimeRateLimits stores a proactive runtime-level rate-limit snapshot
// collected by the daemon independently of task execution (including explicit
// unavailable statuses when a provider's quota endpoint cannot be queried).
func (h *Handler) ReportRuntimeRateLimits(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRateLimitBodyBytes)
	rt, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	decodeAndStoreRuntimeRateLimits(r.Context(), w, r, h.Queries, rt.ID, rt.WorkspaceID, "daemon_id", rt.DaemonID.String)
}

// GetRuntimeRateLimits returns a runtime's latest rate-limit snapshot and
// authoritative shared-quota scope to a member who may read the runtime.
// A runtime that has not reported one answers 200 with rate_limits: null so
// readers can distinguish "never observed" from "0%".
func (h *Handler) GetRuntimeRateLimits(w http.ResponseWriter, r *http.Request) {
	rt, _, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	row, err := h.Queries.GetRuntimeRateLimit(r.Context(), rt.ID)
	if err != nil {
		if isNotFound(err) {
			resp := map[string]any{"rate_limits": nil}
			if scope := h.resolveRuntimeSharedScope(r.Context(), rt, ""); scope != nil {
				resp["shared_scope"] = scope
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if writeQueryCancellation(w, r, err) {
			return
		}
		slog.Warn("load runtime rate limits failed", "runtime_id", uuidToString(rt.ID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load rate limits")
		return
	}

	var snap runtimeRateLimitSnapshot
	if err := json.Unmarshal(row.Snapshot, &snap); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"rate_limits": json.RawMessage(row.Snapshot)})
		return
	}
	if scope := h.resolveRuntimeSharedScope(r.Context(), rt, snap.PoolID); scope != nil {
		snap.SharedScope = scope
	}
	writeJSON(w, http.StatusOK, map[string]any{"rate_limits": snap})
}

func (h *Handler) resolveRuntimeSharedScope(ctx context.Context, rt db.AgentRuntime, poolID string) *runtimeRateLimitSharedScope {
	runtimes, err := h.Queries.ListAgentRuntimes(ctx, rt.WorkspaceID)
	if err != nil {
		return nil
	}
	agents, err := h.Queries.ListAgents(ctx, rt.WorkspaceID)
	if err != nil {
		return nil
	}
	var poolByRuntime map[string]string
	if strings.TrimSpace(poolID) != "" {
		rows, err := h.Queries.ListRuntimeRateLimitsByWorkspace(ctx, rt.WorkspaceID)
		if err == nil {
			poolByRuntime = make(map[string]string, len(rows))
			for _, row := range rows {
				var s runtimeRateLimitSnapshot
				if json.Unmarshal(row.Snapshot, &s) == nil && strings.TrimSpace(s.PoolID) != "" {
					poolByRuntime[uuidToString(row.RuntimeID)] = strings.TrimSpace(s.PoolID)
				}
			}
		}
	}
	return computeRuntimeSharedScope(rt, poolID, runtimes, agents, poolByRuntime)
}

// computeRuntimeSharedScope derives the authoritative shared-quota scope for a
// runtime: all unarchived workspace agents bound to either the same runtime or
// another runtime sharing the same provider + hashed PoolID.
func computeRuntimeSharedScope(
	target db.AgentRuntime,
	targetPoolID string,
	runtimes []db.AgentRuntime,
	agents []db.Agent,
	poolByRuntime map[string]string,
) *runtimeRateLimitSharedScope {
	targetID := uuidToString(target.ID)
	cleanPool := strings.TrimSpace(targetPoolID)

	matchedRuntimeIDs := map[string]bool{targetID: true}
	if cleanPool != "" {
		for _, rt := range runtimes {
			rid := uuidToString(rt.ID)
			if rid == targetID {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(rt.Provider), strings.TrimSpace(target.Provider)) {
				continue
			}
			if strings.TrimSpace(poolByRuntime[rid]) == cleanPool {
				matchedRuntimeIDs[rid] = true
			}
		}
	}

	type agentRef struct {
		id   string
		name string
	}
	var matchedAgents []agentRef
	for _, a := range agents {
		if a.ArchivedAt.Valid || !a.RuntimeID.Valid {
			continue
		}
		if matchedRuntimeIDs[uuidToString(a.RuntimeID)] {
			matchedAgents = append(matchedAgents, agentRef{
				id:   uuidToString(a.ID),
				name: a.Name,
			})
		}
	}

	if len(matchedRuntimeIDs) <= 1 && len(matchedAgents) <= 1 {
		return nil
	}

	sort.Slice(matchedAgents, func(i, j int) bool {
		if matchedAgents[i].name != matchedAgents[j].name {
			return matchedAgents[i].name < matchedAgents[j].name
		}
		return matchedAgents[i].id < matchedAgents[j].id
	})

	runtimeIDs := make([]string, 0, len(matchedRuntimeIDs))
	for rid := range matchedRuntimeIDs {
		runtimeIDs = append(runtimeIDs, rid)
	}
	sort.Strings(runtimeIDs)

	agentIDs := make([]string, 0, len(matchedAgents))
	agentNames := make([]string, 0, len(matchedAgents))
	for _, ref := range matchedAgents {
		agentIDs = append(agentIDs, ref.id)
		if strings.TrimSpace(ref.name) != "" {
			agentNames = append(agentNames, ref.name)
		}
	}

	label := strings.TrimSpace(target.Name)
	if len(matchedRuntimeIDs) > 1 {
		providerLabel := strings.TrimSpace(target.Provider)
		if providerLabel == "" {
			providerLabel = "共享账号"
		}
		label = providerLabel + " 共享额度池"
	} else if label == "" {
		label = strings.TrimSpace(target.Provider)
	}

	return &runtimeRateLimitSharedScope{
		PoolID:     cleanPool,
		Label:      label,
		RuntimeIDs: runtimeIDs,
		AgentIDs:   agentIDs,
		AgentNames: agentNames,
	}
}
