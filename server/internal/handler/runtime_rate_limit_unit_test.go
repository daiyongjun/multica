package handler

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestRuntimeRateLimitSnapshotNormalize_AvailabilityAndPoolID(t *testing.T) {
	now := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	used := 6.0

	// Unavailable snapshot strips any windows and preserves reason + observed_at.
	unavail := runtimeRateLimitSnapshot{
		Availability:      "unavailable",
		UnavailableReason: "cli_not_logged_in",
		Source:            "codex-cli",
		PoolID:            "codex:112233445566",
		Windows:           []runtimeRateLimitWindow{{Kind: "session", UsedPercent: &used, WindowMinutes: 300}},
		SharedScope:       &runtimeRateLimitSharedScope{Label: "spoofed"},
		ObservedAt:        now,
	}
	if !unavail.normalize(now) {
		t.Fatalf("expected unavailable snapshot to normalize")
	}
	if len(unavail.Windows) != 0 {
		t.Fatalf("unavailable snapshot kept windows: %+v", unavail.Windows)
	}
	if unavail.SharedScope != nil {
		t.Fatalf("normalize must strip daemon-supplied shared_scope")
	}

	// Invalid availability rejected.
	bad := unavail
	bad.Availability = "mystery"
	if bad.normalize(now) {
		t.Fatalf("expected invalid availability to be rejected")
	}
}

func TestComputeRuntimeSharedScope_SameRuntimeAndCrossRuntimePool(t *testing.T) {
	rt1ID := parseUUID("11111111-1111-1111-1111-111111111111")
	rt2ID := parseUUID("22222222-2222-2222-2222-222222222222")
	rtOtherID := parseUUID("33333333-3333-3333-3333-333333333333")

	rt1 := db.AgentRuntime{ID: rt1ID, Name: "Codex (Mac.lan)", Provider: "codex"}
	rt2 := db.AgentRuntime{ID: rt2ID, Name: "Codex (Win)", Provider: "codex"}
	rtOther := db.AgentRuntime{ID: rtOtherID, Name: "Antigravity (Mac.lan)", Provider: "antigravity"}

	a1 := db.Agent{ID: parseUUID("aaaa1111-1111-1111-1111-111111111111"), Name: "司小懿", RuntimeID: rt1ID}
	a2 := db.Agent{ID: parseUUID("aaaa2222-2222-2222-2222-222222222222"), Name: "张小飞", RuntimeID: rt2ID}
	a3 := db.Agent{ID: parseUUID("aaaa3333-3333-3333-3333-333333333333"), Name: "曹小操", RuntimeID: rtOtherID}
	aArchived := db.Agent{
		ID:         parseUUID("aaaa4444-4444-4444-4444-444444444444"),
		Name:       "已归档",
		RuntimeID:  rt1ID,
		ArchivedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}

	// Cross-runtime shared pool via identical pool_id.
	scope := computeRuntimeSharedScope(
		rt1,
		"codex:abcdef012345",
		[]db.AgentRuntime{rt1, rt2, rtOther},
		[]db.Agent{a1, a2, a3, aArchived},
		map[string]string{
			uuidToString(rt1ID):     "codex:abcdef012345",
			uuidToString(rt2ID):     "codex:abcdef012345",
			uuidToString(rtOtherID): "codex:abcdef012345", // different provider must not merge
		},
	)
	if scope == nil {
		t.Fatalf("expected non-nil cross-runtime shared scope")
	}
	if scope.PoolID != "codex:abcdef012345" || len(scope.RuntimeIDs) != 2 || len(scope.AgentNames) != 2 {
		t.Fatalf("unexpected shared scope: %+v", scope)
	}
	if scope.AgentNames[0] != "司小懿" || scope.AgentNames[1] != "张小飞" {
		t.Fatalf("unexpected agent names: %+v", scope.AgentNames)
	}

	// Single runtime + single agent yields nil shared scope.
	solo := computeRuntimeSharedScope(rtOther, "", []db.AgentRuntime{rtOther}, []db.Agent{a3}, nil)
	if solo != nil {
		t.Fatalf("expected nil scope for solo agent/runtime, got %+v", solo)
	}
}
