package daemon

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestRuntimeRateLimitCollector_PublishesRealAndUnavailableAndStopsOn404(t *testing.T) {
	usedSession := 6.0
	usedWeekly := 47.0
	resetsAt := time.Date(2026, 12, 5, 10, 21, 51, 0, time.UTC)
	now := time.Date(2026, 12, 5, 5, 27, 0, 0, time.UTC)

	type postRecord struct {
		runtimeID string
		snap      agent.RateLimitSnapshot
	}
	var posted []postRecord
	probeCount := 0

	collector := &runtimeRateLimitCollector{
		probeFn: func(_ context.Context, cfg agent.RateLimitProbeConfig) agent.RateLimitSnapshot {
			probeCount++
			if cfg.Provider == "codex" {
				return agent.RateLimitSnapshot{
					PlanType:     "plus",
					Status:       agent.RateLimitStatusAllowed,
					Availability: agent.RateLimitAvailabilityAvailable,
					Source:       "codex-cli",
					PoolID:       "codex:112233445566",
					Windows: []agent.RateLimitWindow{
						{Kind: agent.RateLimitWindowSession, UsedPercent: &usedSession, WindowMinutes: 300, ResetsAt: &resetsAt},
						{Kind: agent.RateLimitWindowWeekly, UsedPercent: &usedWeekly, WindowMinutes: 10080, ResetsAt: &resetsAt},
					},
					ObservedAt: now.Add(time.Duration(probeCount) * time.Second),
				}
			}
			return agent.RateLimitSnapshot{
				Availability:      agent.RateLimitAvailabilityUnavailable,
				UnavailableReason: "local_probe_unavailable",
				Source:            "antigravity-local",
				Windows:           []agent.RateLimitWindow{},
				ObservedAt:        now.Add(time.Duration(probeCount) * time.Second),
			}
		},
		postFn: func(_ context.Context, rid string, s agent.RateLimitSnapshot) error {
			posted = append(posted, postRecord{runtimeID: rid, snap: s})
			return nil
		},
		lastReported: make(map[string]agent.RateLimitSnapshot),
	}

	if !collector.probeAndReport(context.Background(), "rt-codex", agent.RateLimitProbeConfig{Provider: "codex"}, true) {
		t.Fatalf("expected codex report to succeed")
	}
	// Non-forced identical snapshot should be deduplicated.
	if !collector.probeAndReport(context.Background(), "rt-codex", agent.RateLimitProbeConfig{Provider: "codex"}, false) {
		t.Fatalf("expected deduplicated codex check to return true")
	}
	if len(posted) != 1 {
		t.Fatalf("posted = %d, want 1 after dedup", len(posted))
	}
	// Antigravity unavailable state must also be published explicitly.
	if !collector.probeAndReport(context.Background(), "rt-agy", agent.RateLimitProbeConfig{Provider: "antigravity"}, true) {
		t.Fatalf("expected antigravity unavailable report to succeed")
	}
	if len(posted) != 2 || posted[1].snap.Availability != agent.RateLimitAvailabilityUnavailable {
		t.Fatalf("second post = %+v, want unavailable", posted)
	}

	// Older server answering 404 disables future runtime-level posts.
	collector.postFn = func(context.Context, string, agent.RateLimitSnapshot) error {
		return &requestError{Method: http.MethodPost, Path: "/api/daemon/runtimes/rt-codex/rate-limits", StatusCode: http.StatusNotFound}
	}
	if collector.probeAndReport(context.Background(), "rt-codex", agent.RateLimitProbeConfig{Provider: "codex"}, true) {
		t.Fatalf("expected 404 to return false and disable collector")
	}
	if !collector.disabled.Load() {
		t.Fatalf("collector should be disabled after 404")
	}
}
