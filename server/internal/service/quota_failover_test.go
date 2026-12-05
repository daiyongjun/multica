package service

import (
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func floatPtr(v float64) *float64 { return &v }

func TestEvaluateRuntimeQuota_RealUnknownExhaustedAndReset(t *testing.T) {
	now := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	past := now.Add(-10 * time.Minute)

	// 1. Nil or unavailable snapshot => Unknown (never preemptively blocked).
	if got := EvaluateRuntimeQuota(nil, now); got.State != QuotaStateUnknown {
		t.Fatalf("nil snapshot state = %q, want unknown", got.State)
	}
	unavail := &agent.RateLimitSnapshot{
		Availability:      agent.RateLimitAvailabilityUnavailable,
		UnavailableReason: "local_probe_unavailable",
		ObservedAt:        now,
	}
	if got := EvaluateRuntimeQuota(unavail, now); got.State != QuotaStateUnknown || got.UnavailableReason != "local_probe_unavailable" {
		t.Fatalf("unavailable snapshot = %+v, want unknown", got)
	}

	// 2. Real Codex windows with remaining headroom => Available with minRemaining.
	avail := &agent.RateLimitSnapshot{
		Availability: agent.RateLimitAvailabilityAvailable,
		PlanType:     "plus",
		Status:       agent.RateLimitStatusAllowed,
		PoolID:       "codex:112233445566",
		Windows: []agent.RateLimitWindow{
			{Kind: agent.RateLimitWindowSession, UsedPercent: floatPtr(6), WindowMinutes: 300, ResetsAt: &future},
			{Kind: agent.RateLimitWindowWeekly, UsedPercent: floatPtr(47), WindowMinutes: 10080, ResetsAt: &future},
		},
		ObservedAt: now,
	}
	evalAvail := EvaluateRuntimeQuota(avail, now)
	if evalAvail.State != QuotaStateAvailable || evalAvail.MinRemainingPercent == nil || *evalAvail.MinRemainingPercent != 53 {
		t.Fatalf("available eval = %+v, want available minRemaining=53", evalAvail)
	}

	// 3. Exhausted window (100% used, not yet reset, no credits) => Exhausted.
	exhausted := &agent.RateLimitSnapshot{
		Availability: agent.RateLimitAvailabilityAvailable,
		Status:       agent.RateLimitStatusRejected,
		PoolID:       "codex:112233445566",
		Windows: []agent.RateLimitWindow{
			{Kind: agent.RateLimitWindowSession, UsedPercent: floatPtr(100), WindowMinutes: 300, ResetsAt: &future},
		},
		ObservedAt: now,
	}
	evalExh := EvaluateRuntimeQuota(exhausted, now)
	if evalExh.State != QuotaStateExhausted || evalExh.EarliestResetAt == nil || !evalExh.EarliestResetAt.Equal(future) {
		t.Fatalf("exhausted eval = %+v, want exhausted with resetAt=%v", evalExh, future)
	}

	// 4. Exhausted window whose reset timestamp already passed => NOT exhausted.
	expired := &agent.RateLimitSnapshot{
		Availability: agent.RateLimitAvailabilityAvailable,
		Status:       agent.RateLimitStatusRejected,
		Windows: []agent.RateLimitWindow{
			{Kind: agent.RateLimitWindowSession, UsedPercent: floatPtr(100), WindowMinutes: 300, ResetsAt: &past},
		},
		ObservedAt: past.Add(-time.Hour),
	}
	if got := EvaluateRuntimeQuota(expired, now); got.State == QuotaStateExhausted {
		t.Fatalf("expired reset window should not stay exhausted: %+v", got)
	}

	// 5. Prepaid credits cover an exhausted plan window => NOT exhausted.
	withCredits := *exhausted
	withCredits.Credits = &agent.RateLimitCredits{HasCredits: true, Balance: "50"}
	if got := EvaluateRuntimeQuota(&withCredits, now); got.State == QuotaStateExhausted {
		t.Fatalf("credits fallback should prevent exhausted verdict: %+v", got)
	}
}

func TestSelectQuotaFailoverCandidate_SkipsSharedPoolAndPermissions(t *testing.T) {
	remHigh := 82.0
	remLow := 15.0

	sharedPool := QuotaPoolKey("rt-codex-mac", "codex", "codex:shared123456")

	decision := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    "agent-sixiaoyi",
		VisitedAgents:    []string{"agent-sixiaoyi"},
		ExcludedPools:    []string{sharedPool},
		ExcludedRuntimes: []string{"rt-codex-mac"},
		Candidates: []QuotaFailoverCandidate{
			// Same shared quota pool (different runtime, same provider account) -> MUST skip!
			{
				AgentID:              "agent-zhangxiaofei",
				AgentName:            "张小飞",
				AgentStatus:          "idle",
				RuntimeID:            "rt-codex-win",
				Provider:             "codex",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				MaxConcurrentTasks:   6,
				PoolKey:              QuotaPoolKey("rt-codex-win", "codex", "codex:shared123456"),
				Quota:                QuotaEvaluation{State: QuotaStateAvailable, MinRemainingPercent: &remHigh},
			},
			// Offline runtime -> skip.
			{
				AgentID:              "agent-offline",
				AgentName:            "离线助手",
				AgentStatus:          "idle",
				RuntimeID:            "rt-claude-off",
				Provider:             "claude",
				RuntimeOnline:        false,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				MaxConcurrentTasks:   6,
				PoolKey:              QuotaPoolKey("rt-claude-off", "claude", ""),
				Quota:                QuotaEvaluation{State: QuotaStateUnknown},
			},
			// No project permission -> skip.
			{
				AgentID:              "agent-noperm",
				AgentName:            "无权助手",
				AgentStatus:          "idle",
				RuntimeID:            "rt-claude-ok",
				Provider:             "claude",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: false,
				MaxConcurrentTasks:   6,
				PoolKey:              QuotaPoolKey("rt-claude-ok", "claude", "claude:other"),
				Quota:                QuotaEvaluation{State: QuotaStateAvailable, MinRemainingPercent: &remHigh},
			},
			// Eligible unknown-quota candidate (Antigravity): allowed, ranked below known-available.
			{
				AgentID:              "agent-caoxiaocao",
				AgentName:            "曹小操",
				AgentStatus:          "idle",
				RuntimeID:            "rt-agy-mac",
				Provider:             "antigravity",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				MaxConcurrentTasks:   6,
				PoolKey:              QuotaPoolKey("rt-agy-mac", "antigravity", ""),
				Quota:                QuotaEvaluation{State: QuotaStateUnknown},
			},
			// Eligible known-available candidate in a different pool -> wins!
			{
				AgentID:              "agent-claude-backup",
				AgentName:            "诸葛小亮",
				AgentStatus:          "idle",
				RuntimeID:            "rt-claude-mac",
				Provider:             "claude",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				MaxConcurrentTasks:   6,
				PoolKey:              QuotaPoolKey("rt-claude-mac", "claude", "claude:pool999"),
				Quota:                QuotaEvaluation{State: QuotaStateAvailable, MinRemainingPercent: &remLow},
			},
		},
	})

	if decision.Selected == nil || decision.Selected.AgentID != "agent-claude-backup" {
		t.Fatalf("selected = %+v, want agent-claude-backup", decision.Selected)
	}
	// Verify 张小飞 was excluded specifically for sharing the restricted quota pool.
	foundSharedExclusion := false
	for _, ex := range decision.Excluded {
		if ex.AgentID == "agent-zhangxiaofei" && strings.Contains(ex.Reason, "共享同一额度池") {
			foundSharedExclusion = true
		}
	}
	if !foundSharedExclusion {
		t.Fatalf("expected 张小飞 excluded for shared pool, got %+v", decision.Excluded)
	}
}

func TestSelectQuotaFailoverCandidate_AllowsUnknownQuotaCandidateAndBlocksWhenNone(t *testing.T) {
	// Scenario A: only unknown-quota online agent in another pool exists -> allowed!
	decision := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    "agent-sixiaoyi",
		VisitedAgents:    []string{"agent-sixiaoyi"},
		ExcludedPools:    []string{"runtime:rt-codex"},
		ExcludedRuntimes: []string{"rt-codex"},
		Candidates: []QuotaFailoverCandidate{
			{
				AgentID:              "agent-caoxiaocao",
				AgentName:            "曹小操",
				AgentStatus:          "idle",
				RuntimeID:            "rt-agy",
				Provider:             "antigravity",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				MaxConcurrentTasks:   6,
				PoolKey:              "runtime:rt-agy",
				Quota:                QuotaEvaluation{State: QuotaStateUnknown},
			},
		},
	})
	if decision.Selected == nil || decision.Selected.AgentID != "agent-caoxiaocao" {
		t.Fatalf("unknown-quota candidate should be eligible, got %+v", decision.Selected)
	}

	// Scenario B: all other candidates are either in the restricted pool, offline, or at capacity -> no candidate!
	noCand := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    "agent-sixiaoyi",
		VisitedAgents:    []string{"agent-sixiaoyi"},
		ExcludedPools:    []string{"pool:codex:shared"},
		ExcludedRuntimes: []string{"rt-codex-1"},
		Candidates: []QuotaFailoverCandidate{
			{
				AgentID:              "agent-peer",
				AgentName:            "同池伙伴",
				RuntimeID:            "rt-codex-2",
				Provider:             "codex",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				PoolKey:              "pool:codex:shared",
				Quota:                QuotaEvaluation{State: QuotaStateAvailable},
			},
			{
				AgentID:              "agent-full",
				AgentName:            "满载助手",
				RuntimeID:            "rt-agy",
				Provider:             "antigravity",
				RuntimeOnline:        true,
				RuntimeAccessAllowed: true,
				AgentInvokeAllowed:   true,
				ProjectAccessAllowed: true,
				RunningTasks:         6,
				MaxConcurrentTasks:   6,
				PoolKey:              "runtime:rt-agy",
				Quota:                QuotaEvaluation{State: QuotaStateUnknown},
			},
		},
	})
	if noCand.Selected != nil {
		t.Fatalf("expected nil candidate when all excluded, got %+v", noCand.Selected)
	}
	if len(noCand.Excluded) != 2 {
		t.Fatalf("expected 2 exclusion explanations, got %+v", noCand.Excluded)
	}

	reset := time.Date(2026, 12, 5, 10, 21, 51, 0, time.UTC)
	report := BuildQuotaFailoverBlockedReport("司小懿", "429 Too Many Requests", []string{"pool:codex:shared"}, &reset, noCand.Excluded)
	if !strings.Contains(report, "暂无可接手的候选智能体") || !strings.Contains(report, "2026-12-05T10:21:51Z") || !strings.Contains(report, "同池伙伴") {
		t.Fatalf("blocked report missing key details: %s", report)
	}
}

func TestQuotaFailoverHandoffLineageAndExternalVerification(t *testing.T) {
	reset := time.Date(2026, 12, 5, 10, 21, 51, 0, time.UTC)
	lineage := QuotaFailoverLineage{
		Hop:             1,
		FromTaskID:      "task-001",
		FromAgentID:     "agent-sixiaoyi",
		VisitedAgents:   []string{"agent-sixiaoyi"},
		ExcludedPools:   []string{"pool:codex:shared"},
		ExcludedRuntime: []string{"rt-codex-mac"},
	}

	note := BuildQuotaFailoverHandoffNote(
		lineage,
		"司小懿",
		"曹小操",
		"Individual quota reached. Resets in 1h7m50s.",
		"feat/luos-80-wip",
		"",
		&reset,
	)

	if !strings.Contains(note, "核对当前实际状态再续跑") || !strings.Contains(note, "feat/luos-80-wip") || !strings.Contains(note, "task-001") {
		t.Fatalf("handoff note missing required verification/context details:\n%s", note)
	}

	parsed := ParseQuotaFailoverLineage(note)
	if parsed.Hop != 1 || parsed.FromTaskID != "task-001" || len(parsed.ExcludedPools) != 1 || parsed.ExcludedPools[0] != "pool:codex:shared" {
		t.Fatalf("parsed lineage mismatch: %+v", parsed)
	}
}

func TestIsExplicitRateLimitOrQuotaFailure(t *testing.T) {
	if !IsExplicitRateLimitOrQuotaFailure(taskfailure.ReasonAgentProviderQuotaLimit.String(), "") {
		t.Fatalf("expected provider_quota_limit to match")
	}
	if !IsExplicitRateLimitOrQuotaFailure(taskfailure.ReasonAgentProviderCapacityOrRateLimit.String(), "") {
		t.Fatalf("expected provider_capacity_or_rate_limit to match")
	}
	if !IsExplicitRateLimitOrQuotaFailure("", "Individual quota reached. Please upgrade your subscription.") {
		t.Fatalf("expected raw Antigravity quota error to classify and match")
	}
	if IsExplicitRateLimitOrQuotaFailure(taskfailure.ReasonAgentProviderNetwork.String(), "connection reset by peer") {
		t.Fatalf("network error must not trigger quota failover")
	}
}

func TestQuotaFailover_MultiHopExcludesAccumulatedPoolsAndPreventsLoops(t *testing.T) {
	poolCodex := QuotaPoolKey("rt-codex-1", "codex", "codex:acctA")
	poolClaude := QuotaPoolKey("rt-claude-1", "claude", "claude:acctB")

	// Hop 1: Codex fails -> hands off to Claude, recording poolCodex.
	lineage1 := QuotaFailoverLineage{
		Hop:             1,
		FromTaskID:      "task-hop-0",
		FromAgentID:     "agent-codex-1",
		VisitedAgents:   []string{"agent-codex-1"},
		ExcludedPools:   []string{poolCodex},
		ExcludedRuntime: []string{"rt-codex-1"},
	}
	note1 := BuildQuotaFailoverHandoffNote(lineage1, "司小懿", "诸葛小亮", "429 rate limit", "feat/wip", "", nil)

	// Hop 2: Claude also hits rate limit -> parse lineage from note1, add poolClaude.
	lineage2 := ParseQuotaFailoverLineage(note1)
	lineage2.Hop++
	lineage2.FromTaskID = "task-hop-1"
	lineage2.FromAgentID = "agent-claude-1"
	lineage2.VisitedAgents = appendUniqueString(lineage2.VisitedAgents, "agent-claude-1")
	lineage2.ExcludedPools = appendUniqueString(lineage2.ExcludedPools, poolClaude)
	lineage2.ExcludedRuntime = appendUniqueString(lineage2.ExcludedRuntime, "rt-claude-1")

	decision := SelectQuotaFailoverCandidate(QuotaFailoverSelectionInput{
		SourceAgentID:    "agent-claude-1",
		VisitedAgents:    lineage2.VisitedAgents,
		ExcludedPools:    lineage2.ExcludedPools,
		ExcludedRuntimes: lineage2.ExcludedRuntime,
		Candidates: []QuotaFailoverCandidate{
			// Original Codex agent -> visited, skipped.
			{AgentID: "agent-codex-1", AgentName: "司小懿", RuntimeID: "rt-codex-1", Provider: "codex", RuntimeOnline: true, RuntimeAccessAllowed: true, AgentInvokeAllowed: true, ProjectAccessAllowed: true, PoolKey: poolCodex},
			// Another Codex agent in same poolCodex -> excluded pool, skipped.
			{AgentID: "agent-codex-2", AgentName: "张小飞", RuntimeID: "rt-codex-2", Provider: "codex", RuntimeOnline: true, RuntimeAccessAllowed: true, AgentInvokeAllowed: true, ProjectAccessAllowed: true, PoolKey: poolCodex},
			// Another Claude agent in same poolClaude -> excluded pool, skipped.
			{AgentID: "agent-claude-2", AgentName: "庞小统", RuntimeID: "rt-claude-2", Provider: "claude", RuntimeOnline: true, RuntimeAccessAllowed: true, AgentInvokeAllowed: true, ProjectAccessAllowed: true, PoolKey: poolClaude},
			// Antigravity agent in third pool (quota unknown) -> eligible!
			{AgentID: "agent-agy-1", AgentName: "曹小操", AgentStatus: "idle", RuntimeID: "rt-agy-1", Provider: "antigravity", RuntimeOnline: true, RuntimeAccessAllowed: true, AgentInvokeAllowed: true, ProjectAccessAllowed: true, PoolKey: "runtime:rt-agy-1", Quota: QuotaEvaluation{State: QuotaStateUnknown}},
		},
	})
	if decision.Selected == nil || decision.Selected.AgentID != "agent-agy-1" {
		t.Fatalf("hop 2 selected = %+v, want agent-agy-1", decision.Selected)
	}
	if len(decision.Excluded) != 3 {
		t.Fatalf("expected 3 excluded candidates across both limited pools, got %+v", decision.Excluded)
	}
}
