package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/redact"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// ErrQuotaFailoverBlocked is returned when a dispatch hits an explicitly
// rate-limited or quota-exhausted runtime and no eligible failover candidate
// is available in the workspace.
var ErrQuotaFailoverBlocked = errors.New("quota exhausted and no eligible failover agent available")

const (
	quotaFailoverMaxHops       = 4
	quotaFailoverMarkerPrefix  = "<!-- quota-failover:"
	quotaFailoverMarkerSuffix  = " -->"
	quotaFailoverMaxErrorRunes = 300
)

// QuotaState classifies a runtime's known quota state for scheduling decisions.
type QuotaState string

const (
	QuotaStateUnknown   QuotaState = "unknown"
	QuotaStateAvailable QuotaState = "available"
	QuotaStateExhausted QuotaState = "exhausted"
)

// QuotaEvaluation summarizes whether a runtime is explicitly exhausted or
// available. Unknown quota MUST NEVER be treated as exhausted: callers let
// unknown runtimes execute and judge from the actual run outcome.
type QuotaEvaluation struct {
	State               QuotaState
	MinRemainingPercent *float64
	EarliestResetAt     *time.Time
	PoolID              string
	UnavailableReason   string
	Reason              string
}

// ParseRateLimitSnapshot decodes a stored runtime_rate_limit JSONB blob.
func ParseRateLimitSnapshot(raw []byte) *agent.RateLimitSnapshot {
	if len(raw) == 0 {
		return nil
	}
	var snap agent.RateLimitSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil
	}
	return &snap
}

// EvaluateRuntimeQuota determines whether a runtime's stored rate-limit
// snapshot proves explicit exhaustion/rate-limiting at `now`.
//
// Invariants:
//   - Nil snapshot or Availability == "unavailable" always yields QuotaStateUnknown.
//   - Windows whose resets_at <= now have already reset and are ignored.
//   - Credits with Unlimited or HasCredits prevent window exhaustion from
//     blocking execution.
//   - Only explicit rejection or an active window >= 100% used yields
//     QuotaStateExhausted.
func EvaluateRuntimeQuota(snap *agent.RateLimitSnapshot, now time.Time) QuotaEvaluation {
	if snap == nil {
		return QuotaEvaluation{State: QuotaStateUnknown}
	}
	eval := QuotaEvaluation{
		State:             QuotaStateUnknown,
		PoolID:            strings.TrimSpace(snap.PoolID),
		UnavailableReason: strings.TrimSpace(snap.UnavailableReason),
	}
	if strings.EqualFold(strings.TrimSpace(snap.Availability), agent.RateLimitAvailabilityUnavailable) {
		return eval
	}

	hasCreditsFallback := snap.Credits != nil && (snap.Credits.Unlimited || snap.Credits.HasCredits)
	var minRemaining *float64
	var earliestReset *time.Time
	activeWindowExhausted := false
	hasAnyResetWindow := false
	allWindowsReset := len(snap.Windows) > 0

	for _, w := range snap.Windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			hasAnyResetWindow = true
			continue
		}
		allWindowsReset = false
		if w.ResetsAt != nil && (earliestReset == nil || w.ResetsAt.Before(*earliestReset)) {
			t := w.ResetsAt.UTC()
			earliestReset = &t
		}
		if w.UsedPercent != nil && !math.IsNaN(*w.UsedPercent) && !math.IsInf(*w.UsedPercent, 0) {
			rem := math.Max(0, math.Min(100, 100-*w.UsedPercent))
			if minRemaining == nil || rem < *minRemaining {
				v := rem
				minRemaining = &v
			}
			if *w.UsedPercent >= 100 {
				activeWindowExhausted = true
			}
		}
		if strings.EqualFold(w.Status, agent.RateLimitStatusRejected) {
			activeWindowExhausted = true
		}
	}
	eval.MinRemainingPercent = minRemaining
	eval.EarliestResetAt = earliestReset

	// Top-level rejected verdict is respected unless every known window has
	// already passed its reset timestamp.
	statusRejected := strings.EqualFold(snap.Status, agent.RateLimitStatusRejected) && !(hasAnyResetWindow && allWindowsReset)
	if (activeWindowExhausted || statusRejected) && !hasCreditsFallback {
		eval.State = QuotaStateExhausted
		if activeWindowExhausted {
			eval.Reason = "quota_window_exhausted"
		} else {
			eval.Reason = "provider_rate_limit_rejected"
		}
		return eval
	}
	if minRemaining != nil || strings.EqualFold(snap.Status, agent.RateLimitStatusAllowed) || strings.EqualFold(snap.Status, agent.RateLimitStatusWarning) {
		eval.State = QuotaStateAvailable
		return eval
	}
	return eval
}

// QuotaPoolKey returns the canonical pool key used to group runtimes/agents
// sharing a quota bucket. Same provider + non-empty hashed pool_id groups
// across runtimes; otherwise the runtime ID itself scopes all agents on it.
func QuotaPoolKey(runtimeID, provider, poolID string) string {
	cleanPool := strings.TrimSpace(poolID)
	if cleanPool != "" {
		cleanProvider := strings.ToLower(strings.TrimSpace(provider))
		if cleanProvider != "" {
			return "pool:" + cleanProvider + ":" + cleanPool
		}
		return "pool:" + cleanPool
	}
	cleanRT := strings.ToLower(strings.TrimSpace(runtimeID))
	if cleanRT == "" {
		return ""
	}
	return "runtime:" + cleanRT
}

// IsExplicitRateLimitOrQuotaFailure reports whether a task failure represents
// an explicit provider rate limit or quota exhaustion eligible for immediate
// failover.
func IsExplicitRateLimitOrQuotaFailure(failureReason, errMsg string) bool {
	reason := strings.TrimSpace(failureReason)
	if reason == "" && strings.TrimSpace(errMsg) != "" {
		reason = taskfailure.Classify(errMsg).String()
	}
	switch taskfailure.Reason(reason) {
	case taskfailure.ReasonAgentProviderQuotaLimit,
		taskfailure.ReasonAgentProviderCapacityOrRateLimit:
		return true
	default:
		return false
	}
}

// QuotaFailoverLineage tracks previously attempted agents and excluded quota
// pools across hops so a failing task never loops or bounces into another
// agent on the same limited quota pool.
type QuotaFailoverLineage struct {
	Hop             int      `json:"hop"`
	FromTaskID      string   `json:"from_task_id,omitempty"`
	FromAgentID     string   `json:"from_agent_id,omitempty"`
	VisitedAgents   []string `json:"visited_agents,omitempty"`
	ExcludedPools   []string `json:"excluded_pools,omitempty"`
	ExcludedRuntime []string `json:"excluded_runtimes,omitempty"`
}

// ParseQuotaFailoverLineage extracts failover lineage embedded in a task's
// handoff note, returning an empty lineage when none is present.
func ParseQuotaFailoverLineage(handoffNote string) QuotaFailoverLineage {
	start := strings.Index(handoffNote, quotaFailoverMarkerPrefix)
	if start < 0 {
		return QuotaFailoverLineage{}
	}
	rest := handoffNote[start+len(quotaFailoverMarkerPrefix):]
	end := strings.Index(rest, quotaFailoverMarkerSuffix)
	if end < 0 {
		return QuotaFailoverLineage{}
	}
	var lineage QuotaFailoverLineage
	if err := json.Unmarshal([]byte(rest[:end]), &lineage); err != nil {
		return QuotaFailoverLineage{}
	}
	return lineage
}

func appendUniqueString(slice []string, val string) []string {
	clean := strings.TrimSpace(val)
	if clean == "" {
		return slice
	}
	for _, existing := range slice {
		if existing == clean {
			return slice
		}
	}
	return append(slice, clean)
}

// QuotaFailoverCandidate describes one workspace agent evaluated for taking
// over a rate-limited / quota-exhausted task.
type QuotaFailoverCandidate struct {
	AgentID               string
	AgentName             string
	AgentStatus           string
	Archived              bool
	RuntimeID             string
	RuntimeName           string
	Provider              string
	RuntimeOnline         bool
	RuntimeAccessAllowed  bool
	AgentInvokeAllowed    bool
	ProjectAccessAllowed  bool
	RunningTasks          int32
	MaxConcurrentTasks    int32
	RuntimeRunningTasks   int32
	RuntimeMaxConcurrent  int32
	Quota                 QuotaEvaluation
	PoolKey               string
}

// QuotaFailoverExcluded records why a specific agent could not take over.
type QuotaFailoverExcluded struct {
	AgentID   string
	AgentName string
	Reason    string
}

// QuotaFailoverSelectionInput holds all inputs for pure candidate selection.
type QuotaFailoverSelectionInput struct {
	SourceAgentID    string
	VisitedAgents    []string
	ExcludedPools    []string
	ExcludedRuntimes []string
	Candidates       []QuotaFailoverCandidate
}

// QuotaFailoverDecision is the deterministic result of candidate selection.
type QuotaFailoverDecision struct {
	Selected *QuotaFailoverCandidate
	Excluded []QuotaFailoverExcluded
}

// SelectQuotaFailoverCandidate chooses the best eligible takeover agent while
// enforcing:
//   - online runtime
//   - runtime + agent + private-project permissions
//   - available concurrency capacity
//   - skipping visited agents, excluded runtimes, and the entire restricted
//     quota pool (same runtime_id or same provider pool_id)
//   - skipping candidates whose own quota is explicitly exhausted, while
//     ALLOWING candidates whose quota is unknown (to judge by real execution).
func SelectQuotaFailoverCandidate(in QuotaFailoverSelectionInput) QuotaFailoverDecision {
	visited := make(map[string]bool, len(in.VisitedAgents)+1)
	if s := strings.TrimSpace(in.SourceAgentID); s != "" {
		visited[s] = true
	}
	for _, id := range in.VisitedAgents {
		if s := strings.TrimSpace(id); s != "" {
			visited[s] = true
		}
	}
	excludedPools := make(map[string]bool, len(in.ExcludedPools))
	for _, p := range in.ExcludedPools {
		if s := strings.TrimSpace(p); s != "" {
			excludedPools[s] = true
		}
	}
	excludedRuntimes := make(map[string]bool, len(in.ExcludedRuntimes))
	for _, r := range in.ExcludedRuntimes {
		if s := strings.TrimSpace(r); s != "" {
			excludedRuntimes[strings.ToLower(s)] = true
		}
	}

	var eligible []QuotaFailoverCandidate
	var excluded []QuotaFailoverExcluded

	for _, c := range in.Candidates {
		if c.Archived {
			continue
		}
		if visited[c.AgentID] {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "已尝试或为原执行智能体"})
			continue
		}
		if c.RuntimeID == "" || !c.RuntimeOnline {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "运行时离线或未绑定"})
			continue
		}
		if excludedRuntimes[strings.ToLower(c.RuntimeID)] || (c.PoolKey != "" && excludedPools[c.PoolKey]) {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "与受限智能体共享同一额度池"})
			continue
		}
		if c.Quota.State == QuotaStateExhausted {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "自身额度已受限或耗尽"})
			continue
		}
		if !c.RuntimeAccessAllowed || !c.AgentInvokeAllowed || !c.ProjectAccessAllowed {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "无任务或运行时执行权限"})
			continue
		}
		if c.MaxConcurrentTasks > 0 && c.RunningTasks >= c.MaxConcurrentTasks {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "已达到智能体并发上限"})
			continue
		}
		if c.RuntimeMaxConcurrent > 0 && c.RuntimeRunningTasks >= c.RuntimeMaxConcurrent {
			excluded = append(excluded, QuotaFailoverExcluded{AgentID: c.AgentID, AgentName: c.AgentName, Reason: "已达到运行时并发上限"})
			continue
		}
		eligible = append(eligible, c)
	}

	if len(eligible) == 0 {
		return QuotaFailoverDecision{Excluded: excluded}
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		aKnown := a.Quota.State == QuotaStateAvailable
		bKnown := b.Quota.State == QuotaStateAvailable
		if aKnown != bKnown {
			return aKnown
		}
		if aKnown && bKnown {
			aRem := -1.0
			if a.Quota.MinRemainingPercent != nil {
				aRem = *a.Quota.MinRemainingPercent
			}
			bRem := -1.0
			if b.Quota.MinRemainingPercent != nil {
				bRem = *b.Quota.MinRemainingPercent
			}
			if math.Abs(aRem-bRem) > 0.01 {
				return aRem > bRem
			}
		}
		aIdle := strings.EqualFold(a.AgentStatus, "idle")
		bIdle := strings.EqualFold(b.AgentStatus, "idle")
		if aIdle != bIdle {
			return aIdle
		}
		if a.RunningTasks != b.RunningTasks {
			return a.RunningTasks < b.RunningTasks
		}
		return a.AgentID < b.AgentID
	})

	chosen := eligible[0]
	return QuotaFailoverDecision{
		Selected: &chosen,
		Excluded: excluded,
	}
}

// BuildQuotaFailoverHandoffNote constructs the handoff note persisted on the
// successor task so the taking-over agent keeps full context, prior progress,
// and mandatory external-action verification instructions before resuming.
func BuildQuotaFailoverHandoffNote(
	lineage QuotaFailoverLineage,
	fromAgentName string,
	toAgentName string,
	reasonSummary string,
	branchName string,
	priorHandoffNote string,
	earliestResetAt *time.Time,
) string {
	markerBytes, _ := json.Marshal(lineage)
	var b strings.Builder
	b.WriteString(quotaFailoverMarkerPrefix)
	b.Write(markerBytes)
	b.WriteString(quotaFailoverMarkerSuffix)
	b.WriteString("\n\n")
	b.WriteString("## 限流/额度耗尽自动转派交接\n\n")
	fmt.Fprintf(&b, "- **转出智能体**：%s\n", fallbackLabel(fromAgentName, lineage.FromAgentID))
	fmt.Fprintf(&b, "- **接手智能体**：%s（第 %d 次转派）\n", fallbackLabel(toAgentName, "候选智能体"), lineage.Hop)
	if lineage.FromTaskID != "" {
		fmt.Fprintf(&b, "- **原任务 ID**：`%s`（已终止，无并发执行）\n", lineage.FromTaskID)
	}
	fmt.Fprintf(&b, "- **触发原因**：%s\n", fallbackLabel(quotaTruncateRunes(redact.Text(reasonSummary), quotaFailoverMaxErrorRunes), "明确限流或额度耗尽"))
	if earliestResetAt != nil {
		fmt.Fprintf(&b, "- **原额度池预计重置**：`%s`\n", earliestResetAt.UTC().Format(time.RFC3339))
	}
	if len(lineage.ExcludedPools) > 0 {
		fmt.Fprintf(&b, "- **已跳过受限额度池**：`%s`\n", strings.Join(lineage.ExcludedPools, "`, `"))
	}
	if strings.TrimSpace(branchName) != "" {
		fmt.Fprintf(&b, "- **已有工作分支**：`%s`\n", strings.TrimSpace(branchName))
	}
	b.WriteString("\n### 续跑前强制核对（防重复外部操作）\n\n")
	b.WriteString("1. 先阅读本工单全部历史评论与已有进度，继承已有任务上下文，不要从零重复探索。\n")
	b.WriteString("2. 若前序执行可能已触发外部操作（Git 分支/提交、PR、评论、工单状态变更、远端构建或 API 写入），**务必先核对当前实际状态再续跑**，避免重复创建或覆盖已完成结果。\n")
	b.WriteString("3. 核对确认后直接从断点继续推进并完成验收交付。\n")
	if cleanPrior := stripQuotaFailoverMarker(priorHandoffNote); cleanPrior != "" {
		b.WriteString("\n### 原交接备注\n\n")
		b.WriteString(cleanPrior)
		b.WriteString("\n")
	}
	return b.String()
}

// BuildQuotaFailoverBlockedReport builds the structured blocking notice posted
// on an issue when no eligible failover candidate exists.
func BuildQuotaFailoverBlockedReport(
	fromAgentName string,
	reasonSummary string,
	excludedPools []string,
	earliestResetAt *time.Time,
	excluded []QuotaFailoverExcluded,
) string {
	var b strings.Builder
	b.WriteString("当前任务因限流或额度耗尽已自动检查转派，但**暂无可接手的候选智能体**，任务已标记为阻塞。\n\n")
	fmt.Fprintf(&b, "- **受限智能体**：%s\n", fallbackLabel(fromAgentName, "当前负责人"))
	fmt.Fprintf(&b, "- **受限原因**：%s\n", fallbackLabel(quotaTruncateRunes(redact.Text(reasonSummary), quotaFailoverMaxErrorRunes), "明确限流或额度耗尽"))
	if earliestResetAt != nil {
		fmt.Fprintf(&b, "- **预计额度重置时间**：`%s`\n", earliestResetAt.UTC().Format(time.RFC3339))
	}
	if len(excludedPools) > 0 {
		fmt.Fprintf(&b, "- **已排除受限额度池**：`%s`\n", strings.Join(excludedPools, "`, `"))
	}
	if len(excluded) > 0 {
		b.WriteString("\n### 候选排查结果\n\n")
		for _, ex := range excluded {
			fmt.Fprintf(&b, "- **%s**：%s\n", fallbackLabel(ex.AgentName, ex.AgentID), ex.Reason)
		}
	} else {
		b.WriteString("\n- 工作区内无其他可用智能体。\n")
	}
	b.WriteString("\n请等待额度重置、补充其他额度池的在线智能体，或人工重新指派后继续。")
	return b.String()
}

func stripQuotaFailoverMarker(note string) string {
	trimmed := strings.TrimSpace(note)
	if !strings.HasPrefix(trimmed, quotaFailoverMarkerPrefix) {
		return trimmed
	}
	if end := strings.Index(trimmed, quotaFailoverMarkerSuffix); end >= 0 {
		return strings.TrimSpace(trimmed[end+len(quotaFailoverMarkerSuffix):])
	}
	return trimmed
}

func fallbackLabel(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

func quotaTruncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

// --- TaskService database integration --------------------------------------

// buildFailoverCandidates loads workspace agents, runtimes, rate-limit
// snapshots, permissions, and running counts to evaluate takeover candidates.
func (s *TaskService) buildFailoverCandidates(
	ctx context.Context,
	issue db.Issue,
	originatorUserID pgtype.UUID,
	accountableUserID pgtype.UUID,
	now time.Time,
) ([]QuotaFailoverCandidate, map[string]QuotaEvaluation, map[string]string, error) {
	agents, err := s.Queries.ListAgents(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list workspace agents: %w", err)
	}
	runtimes, err := s.Queries.ListAgentRuntimes(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list workspace runtimes: %w", err)
	}
	rtMap := make(map[string]db.AgentRuntime, len(runtimes))
	for _, rt := range runtimes {
		rtMap[util.UUIDToString(rt.ID)] = rt
	}

	rateLimitRows, err := s.Queries.ListRuntimeRateLimitsByWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		slog.Warn("quota failover: list runtime rate limits failed", "workspace_id", util.UUIDToString(issue.WorkspaceID), "error", err)
	}
	evalByRuntime := make(map[string]QuotaEvaluation, len(rateLimitRows))
	poolKeyByRuntime := make(map[string]string, len(runtimes))
	for _, row := range rateLimitRows {
		rid := util.UUIDToString(row.RuntimeID)
		evalByRuntime[rid] = EvaluateRuntimeQuota(ParseRateLimitSnapshot(row.Snapshot), now)
	}
	for _, rt := range runtimes {
		rid := util.UUIDToString(rt.ID)
		eval := evalByRuntime[rid]
		poolKeyByRuntime[rid] = QuotaPoolKey(rid, rt.Provider, eval.PoolID)
	}

	effectiveHuman := originatorUserID
	if !effectiveHuman.Valid {
		effectiveHuman = accountableUserID
	}

	candidates := make([]QuotaFailoverCandidate, 0, len(agents))
	for _, a := range agents {
		if a.ArchivedAt.Valid {
			continue
		}
		aid := util.UUIDToString(a.ID)
		rid := ""
		var rt db.AgentRuntime
		hasRT := false
		if a.RuntimeID.Valid {
			rid = util.UUIDToString(a.RuntimeID)
			rt, hasRT = rtMap[rid]
		}
		eval := evalByRuntime[rid]
		if eval.State == "" {
			eval.State = QuotaStateUnknown
		}

		rtAllowed := false
		if hasRT {
			// A runtime authorizes a run if the human (or agent owner for
			// private runtimes) has permission to run on it.
			checkUser := effectiveHuman
			if !checkUser.Valid {
				checkUser = a.OwnerID
			}
			rtAllowed = RuntimeAllowsUser(rt, checkUser)
		}

		invokeAllowed := true
		if effectiveHuman.Valid {
			ok, ierr := s.MemberMayInvokeAgent(ctx, a.ID, effectiveHuman)
			if ierr != nil {
				invokeAllowed = false
			} else {
				invokeAllowed = ok
			}
		}

		projectAllowed := s.guardRunProjectAccess(ctx, issue, a, originatorUserID, accountableUserID) == nil

		runningCount, _ := s.Queries.CountRunningTasks(ctx, a.ID)
		var rtMaxConcurrent int32
		if hasRT && rt.MaxConcurrentTasks.Valid {
			rtMaxConcurrent = rt.MaxConcurrentTasks.Int32
		}

		candidates = append(candidates, QuotaFailoverCandidate{
			AgentID:              aid,
			AgentName:            a.Name,
			AgentStatus:          a.Status,
			Archived:             a.ArchivedAt.Valid,
			RuntimeID:            rid,
			RuntimeName:          rt.Name,
			Provider:             rt.Provider,
			RuntimeOnline:        hasRT && strings.EqualFold(rt.Status, "online"),
			RuntimeAccessAllowed: rtAllowed,
			AgentInvokeAllowed:   invokeAllowed,
			ProjectAccessAllowed: projectAllowed,
			RunningTasks:         int32(runningCount),
			MaxConcurrentTasks:   a.MaxConcurrentTasks,
			RuntimeMaxConcurrent: rtMaxConcurrent,
			Quota:                eval,
			PoolKey:              poolKeyByRuntime[rid],
		})
	}
	return candidates, evalByRuntime, poolKeyByRuntime, nil
}

// preflightIssueDispatchQuota checks whether the target agent's runtime is
// explicitly exhausted before creating an issue task.
//
//   - If quota is available OR unknown (nil / unavailable), it returns the
//     original agent untouched so execution proceeds normally.
//   - If quota is explicitly exhausted, it immediately selects an eligible
//     candidate skipping the restricted pool, or marks the issue blocked when
//     no candidate exists.
func (s *TaskService) preflightIssueDispatchQuota(
	ctx context.Context,
	issue db.Issue,
	targetAgent db.Agent,
	handoffNote string,
	originatorUserID pgtype.UUID,
	accountableUserID pgtype.UUID,
) (resolvedIssue db.Issue, resolvedAgent db.Agent, resolvedHandoff string, redirected bool, err error) {
	resolvedIssue = issue
	resolvedAgent = targetAgent
	resolvedHandoff = handoffNote

	if s == nil || s.Queries == nil || !targetAgent.RuntimeID.Valid {
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, nil
	}
	row, rerr := s.Queries.GetRuntimeRateLimit(ctx, targetAgent.RuntimeID)
	if rerr != nil {
		// No stored rate limit row (unknown quota) -> never block dispatch.
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, nil
	}
	now := time.Now().UTC()
	eval := EvaluateRuntimeQuota(ParseRateLimitSnapshot(row.Snapshot), now)
	if eval.State != QuotaStateExhausted {
		// Available or unknown -> dispatch normally.
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, nil
	}

	candidates, _, poolKeyByRuntime, cerr := s.buildFailoverCandidates(ctx, issue, originatorUserID, accountableUserID, now)
	if cerr != nil {
		slog.Warn("quota preflight: load candidates failed", "issue_id", util.UUIDToString(issue.ID), "error", cerr)
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, nil
	}

	targetAgentID := util.UUIDToString(targetAgent.ID)
	targetRuntimeID := util.UUIDToString(targetAgent.RuntimeID)
	targetPoolKey := poolKeyByRuntime[targetRuntimeID]
	if targetPoolKey == "" {
		targetPoolKey = QuotaPoolKey(targetRuntimeID, "", eval.PoolID)
	}

	lineage := ParseQuotaFailoverLineage(handoffNote)
	lineage.Hop++
	lineage.FromAgentID = targetAgentID
	lineage.VisitedAgents = appendUniqueString(lineage.VisitedAgents, targetAgentID)
	lineage.ExcludedRuntime = appendUniqueString(lineage.ExcludedRuntime, targetRuntimeID)
	lineage.ExcludedPools = appendUniqueString(lineage.ExcludedPools, targetPoolKey)

	if lineage.Hop > quotaFailoverMaxHops {
		s.reportQuotaFailoverBlocked(ctx, issue, targetAgent, "派活预检发现连续多次转派仍命中额度耗尽", lineage.ExcludedPools, eval.EarliestResetAt, nil, pgtype.UUID{})
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, ErrQuotaFailoverBlocked
	}

	decision := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    targetAgentID,
		VisitedAgents:    lineage.VisitedAgents,
		ExcludedPools:    lineage.ExcludedPools,
		ExcludedRuntimes: lineage.ExcludedRuntime,
		Candidates:       candidates,
	})
	if decision.Selected == nil {
		s.reportQuotaFailoverBlocked(ctx, issue, targetAgent, "派活预检命中运行时额度耗尽/限流", lineage.ExcludedPools, eval.EarliestResetAt, decision.Excluded, pgtype.UUID{})
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, ErrQuotaFailoverBlocked
	}

	nextAgentID, perr := util.ParseUUID(decision.Selected.AgentID)
	if perr != nil {
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, fmt.Errorf("parse failover candidate agent id: %w", perr)
	}
	nextAgent, aerr := s.Queries.GetAgent(ctx, nextAgentID)
	if aerr != nil {
		return resolvedIssue, resolvedAgent, resolvedHandoff, false, fmt.Errorf("load failover candidate agent: %w", aerr)
	}

	// Update issue assignee to the selected takeover agent so issue state and
	// future comments stay aligned.
	updatedIssue, uerr := s.Queries.UpdateIssue(ctx, db.UpdateIssueParams{
		ID:           issue.ID,
		AssigneeType: pgtype.Text{String: "agent", Valid: true},
		AssigneeID:   nextAgent.ID,
	})
	if uerr == nil {
		resolvedIssue = updatedIssue
	} else {
		resolvedIssue.AssigneeType = pgtype.Text{String: "agent", Valid: true}
		resolvedIssue.AssigneeID = nextAgent.ID
	}

	resolvedHandoff = BuildQuotaFailoverHandoffNote(
		lineage,
		targetAgent.Name,
		nextAgent.Name,
		"派活预检命中运行时明确限流或额度耗尽",
		"",
		handoffNote,
		eval.EarliestResetAt,
	)
	s.createAgentComment(
		ctx,
		issue.ID,
		targetAgent.ID,
		fmt.Sprintf("派活预检发现 **%s** 所属额度池已受限，已跳过同一额度池并立即转派给 **%s** 接手处理。", targetAgent.Name, nextAgent.Name),
		"progress_update",
		pgtype.UUID{},
		pgtype.UUID{},
	)
	return resolvedIssue, nextAgent, resolvedHandoff, true, nil
}

// tryQuotaFailoverAfterFailure runs immediately after a task transitions to
// terminal `failed` due to an explicit provider rate-limit or quota exhaustion.
// It acquires an issue write lock and verifies no active task exists before
// creating the single immediate successor task, guaranteeing zero concurrency.
func (s *TaskService) tryQuotaFailoverAfterFailure(
	ctx context.Context,
	failedTask db.AgentTaskQueue,
	failureReason string,
	errMsg string,
) (failoverTask *db.AgentTaskQueue, blocked bool) {
	if s == nil || s.Queries == nil || !failedTask.IssueID.Valid {
		return nil, false
	}
	if !IsExplicitRateLimitOrQuotaFailure(failureReason, errMsg) {
		return nil, false
	}

	issue, err := s.Queries.GetIssue(ctx, failedTask.IssueID)
	if err != nil {
		slog.Warn("quota failover: load issue failed", "task_id", util.UUIDToString(failedTask.ID), "error", err)
		return nil, false
	}
	failedAgent, err := s.Queries.GetAgent(ctx, failedTask.AgentID)
	if err != nil {
		slog.Warn("quota failover: load failed agent failed", "task_id", util.UUIDToString(failedTask.ID), "error", err)
		return nil, false
	}

	now := time.Now().UTC()
	candidates, evalByRuntime, poolKeyByRuntime, err := s.buildFailoverCandidates(ctx, issue, failedTask.OriginatorUserID, failedTask.AccountableUserID, now)
	if err != nil {
		slog.Warn("quota failover: build candidates failed", "task_id", util.UUIDToString(failedTask.ID), "error", err)
		return nil, false
	}

	failedAgentID := util.UUIDToString(failedTask.AgentID)
	failedRuntimeID := util.UUIDToString(failedTask.RuntimeID)
	failedEval := evalByRuntime[failedRuntimeID]
	failedPoolKey := poolKeyByRuntime[failedRuntimeID]
	if failedPoolKey == "" {
		failedPoolKey = QuotaPoolKey(failedRuntimeID, "", failedEval.PoolID)
	}

	lineage := ParseQuotaFailoverLineage(failedTask.HandoffNote.String)
	lineage.Hop++
	lineage.FromTaskID = util.UUIDToString(failedTask.ID)
	lineage.FromAgentID = failedAgentID
	lineage.VisitedAgents = appendUniqueString(lineage.VisitedAgents, failedAgentID)
	lineage.ExcludedRuntime = appendUniqueString(lineage.ExcludedRuntime, failedRuntimeID)
	lineage.ExcludedPools = appendUniqueString(lineage.ExcludedPools, failedPoolKey)

	if lineage.Hop > quotaFailoverMaxHops {
		s.reportQuotaFailoverBlocked(ctx, issue, failedAgent, errMsg, lineage.ExcludedPools, failedEval.EarliestResetAt, nil, failedTask.ID)
		return nil, true
	}

	decision := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    failedAgentID,
		VisitedAgents:    lineage.VisitedAgents,
		ExcludedPools:    lineage.ExcludedPools,
		ExcludedRuntimes: lineage.ExcludedRuntime,
		Candidates:       candidates,
	})
	if decision.Selected == nil {
		s.reportQuotaFailoverBlocked(ctx, issue, failedAgent, errMsg, lineage.ExcludedPools, failedEval.EarliestResetAt, decision.Excluded, failedTask.ID)
		return nil, true
	}

	nextAgentID, perr := util.ParseUUID(decision.Selected.AgentID)
	if perr != nil {
		slog.Warn("quota failover: invalid selected agent id", "agent_id", decision.Selected.AgentID, "error", perr)
		return nil, false
	}
	nextAgent, err := s.Queries.GetAgent(ctx, nextAgentID)
	if err != nil || !nextAgent.RuntimeID.Valid {
		slog.Warn("quota failover: load selected agent failed", "agent_id", decision.Selected.AgentID, "error", err)
		return nil, false
	}

	nextOverlay := s.buildRuntimeMCPOverlay(ctx, failedTask.OriginatorUserID, nextAgent)
	handoffNote := BuildQuotaFailoverHandoffNote(
		lineage,
		failedAgent.Name,
		nextAgent.Name,
		errMsg,
		failedTask.BranchName.String,
		failedTask.HandoffNote.String,
		failedEval.EarliestResetAt,
	)

	var created db.AgentTaskQueue
	var createdOK bool
	if txErr := s.runInTx(ctx, func(qtx *db.Queries) error {
		// Serialize failover per issue so two concurrent failures or manual
		// retries cannot enqueue overlapping runs for the same issue.
		if _, lerr := qtx.LockIssueForWrite(ctx, db.LockIssueForWriteParams{
			ID:          issue.ID,
			WorkspaceID: issue.WorkspaceID,
		}); lerr != nil {
			return fmt.Errorf("lock issue for quota failover: %w", lerr)
		}
		active, aerr := qtx.HasActiveTaskForIssue(ctx, issue.ID)
		if aerr != nil {
			return fmt.Errorf("check active issue task: %w", aerr)
		}
		if active {
			slog.Info("quota failover skipped: issue already has an active task",
				"issue_id", util.UUIDToString(issue.ID),
				"failed_task_id", util.UUIDToString(failedTask.ID),
			)
			return nil
		}
		if gerr := guardIssueNotInTriage(ctx, qtx, issue.ID, OriginDerived); gerr != nil {
			return nil
		}
		if _, lerr := qtx.LockAgentForTaskEnqueue(ctx, nextAgent.ID); lerr != nil {
			return fmt.Errorf("lock failover agent: %w", lerr)
		}
		if issue.AssigneeID.Valid && issue.AssigneeID == failedTask.AgentID {
			if _, uerr := qtx.UpdateIssue(ctx, db.UpdateIssueParams{
				ID:           issue.ID,
				SourceTaskID: failedTask.ID,
				AssigneeType: pgtype.Text{String: "agent", Valid: true},
				AssigneeID:   nextAgent.ID,
			}); uerr != nil {
				return fmt.Errorf("reassign issue for quota failover: %w", uerr)
			}
		}
		taskRow, cerr := qtx.CreateAgentTask(ctx, db.CreateAgentTaskParams{
			ID:                   dbid.NewV7(),
			AgentID:              nextAgent.ID,
			RuntimeID:            nextAgent.RuntimeID,
			IssueID:              issue.ID,
			Priority:             failedTask.Priority,
			TriggerCommentID:     failedTask.TriggerCommentID,
			CoalescedCommentIds:  failedTask.CoalescedCommentIds,
			TriggerSummary:       failedTask.TriggerSummary,
			ForceFreshSession:    pgtype.Bool{Bool: true, Valid: true},
			HandoffNote:          pgtype.Text{String: handoffNote, Valid: true},
			OriginatorUserID:     failedTask.OriginatorUserID,
			AccountableUserID:    failedTask.AccountableUserID,
			RuleVersionID:        failedTask.RuleVersionID,
			RuntimeMcpOverlay:    nextOverlay.Overlay,
			RuntimeConnectedApps: nextOverlay.ConnectedApps,
			OriginatorSource:     failedTask.OriginatorSource,
			DelegatedFromTaskID:  failedTask.DelegatedFromTaskID,
			TriggerEvidenceKind:  failedTask.TriggerEvidenceKind,
			TriggerEvidenceRefID: failedTask.TriggerEvidenceRefID,
			HeadSha:              headShaText(s.ResolveIssueReviewSHA(ctx, issue.ID)),
		})
		if cerr != nil {
			if isDuplicatePendingTaskErr(cerr) {
				return nil
			}
			return fmt.Errorf("create failover task: %w", cerr)
		}
		created = taskRow
		createdOK = true
		return nil
	}); txErr != nil {
		slog.Warn("quota failover transaction failed",
			"issue_id", util.UUIDToString(issue.ID),
			"failed_task_id", util.UUIDToString(failedTask.ID),
			"error", txErr,
		)
		return nil, false
	}

	if !createdOK {
		return nil, false
	}

	slog.Info("quota failover task enqueued",
		"failed_task_id", util.UUIDToString(failedTask.ID),
		"failover_task_id", util.UUIDToString(created.ID),
		"from_agent_id", failedAgentID,
		"to_agent_id", decision.Selected.AgentID,
		"hop", lineage.Hop,
	)

	s.createAgentComment(
		ctx,
		issue.ID,
		failedTask.AgentID,
		fmt.Sprintf(
			"**%s** 执行过程中遇到明确限流/额度耗尽（原任务 `%s` 已终止），已跳过受限额度池并立即转派给 **%s**（新任务 `%s`）继续处理；接手前已要求核对已有分支/PR/外部操作状态再续跑。",
			failedAgent.Name,
			util.UUIDToString(failedTask.ID),
			nextAgent.Name,
			util.UUIDToString(created.ID),
		),
		"progress_update",
		failedTask.TriggerCommentID,
		failedTask.ID,
	)
	s.broadcastTaskEvent(ctx, protocol.EventTaskQueued, created)
	s.NotifyTaskEnqueued(ctx, created)
	return &created, false
}

func (s *TaskService) reportQuotaFailoverBlocked(
	ctx context.Context,
	issue db.Issue,
	failedAgent db.Agent,
	reasonSummary string,
	excludedPools []string,
	earliestResetAt *time.Time,
	excluded []QuotaFailoverExcluded,
	sourceTaskID pgtype.UUID,
) {
	if _, err := s.Queries.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{
		ID:           issue.ID,
		Status:       "blocked",
		WorkspaceID:  issue.WorkspaceID,
		SourceTaskID: sourceTaskID,
	}); err != nil {
		slog.Warn("quota failover: mark issue blocked failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
	}
	report := BuildQuotaFailoverBlockedReport(failedAgent.Name, reasonSummary, excludedPools, earliestResetAt, excluded)
	s.createAgentComment(ctx, issue.ID, failedAgent.ID, report, "progress_update", pgtype.UUID{}, sourceTaskID)
}
