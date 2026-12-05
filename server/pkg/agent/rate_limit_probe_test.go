package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeCodexRateLimits_LocalCLIRead(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{
		"tokens": {"account_id": "acct-shared-001", "access_token": "secret-token-never-expose"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 5, 5, 27, 0, 0, time.UTC)
	snap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
		Provider: "codex",
		HomeDir:  home,
		Env:      map[string]string{"CODEX_HOME": codexDir},
		Now:      func() time.Time { return fixedNow },
		CodexRPCFn: func(_ context.Context, _ RateLimitProbeConfig) (json.RawMessage, error) {
			return json.RawMessage(`{
				"rateLimits": {
					"limitId": "codex",
					"primary": {"usedPercent": 6, "windowDurationMins": 300, "resetsAt": 1796466111},
					"secondary": {"usedPercent": 47, "windowDurationMins": 10080, "resetsAt": 1796888469},
					"credits": {"hasCredits": false, "unlimited": false, "balance": "0"},
					"planType": "plus"
				}
			}`), nil
		},
	})

	if snap.Availability != RateLimitAvailabilityAvailable {
		t.Fatalf("availability = %q, want available", snap.Availability)
	}
	if snap.Source != "codex-cli" || snap.PlanType != "plus" || snap.Status != RateLimitStatusAllowed {
		t.Fatalf("meta = source:%q plan:%q status:%q", snap.Source, snap.PlanType, snap.Status)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("windows = %d, want 2", len(snap.Windows))
	}
	if snap.Windows[0].Kind != RateLimitWindowSession || snap.Windows[0].WindowMinutes != 300 || *snap.Windows[0].UsedPercent != 6 {
		t.Fatalf("session window = %+v", snap.Windows[0])
	}
	if snap.Windows[1].Kind != RateLimitWindowWeekly || snap.Windows[1].WindowMinutes != 10080 || *snap.Windows[1].UsedPercent != 47 {
		t.Fatalf("weekly window = %+v", snap.Windows[1])
	}
	if !strings.HasPrefix(snap.PoolID, "codex:") {
		t.Fatalf("pool_id = %q, want codex:<hash>", snap.PoolID)
	}
	if strings.Contains(snap.PoolID, "acct-shared-001") || strings.Contains(snap.PoolID, "secret-token") {
		t.Fatalf("pool_id leaked raw credentials: %q", snap.PoolID)
	}
	if !snap.ObservedAt.Equal(fixedNow) {
		t.Fatalf("observed_at = %v, want %v", snap.ObservedAt, fixedNow)
	}
}

func TestProbeCodexRateLimits_RealSubprocessAppServer(t *testing.T) {
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "fake-codex")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"userAgent":"codex-cli 0.174.0"}}'
      ;;
    *'"method":"account/rateLimits/read"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1796466111},"secondary":{"usedPercent":61,"windowDurationMins":10080,"resetsAt":1796888469},"planType":"plus"}}}'
      exit 0
      ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 5, 5, 0, 0, 0, time.UTC)
	snap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
		Provider:   "codex",
		BinaryPath: scriptPath,
		HomeDir:    dir,
		Env:        map[string]string{"CODEX_HOME": dir},
		Now:        func() time.Time { return fixedNow },
	})

	if snap.Availability != RateLimitAvailabilityAvailable {
		t.Fatalf("availability = %q (reason=%q), want available", snap.Availability, snap.UnavailableReason)
	}
	if snap.Status != RateLimitStatusRejected {
		t.Fatalf("status = %q, want rejected when primary window is 100%%", snap.Status)
	}
	if len(snap.Windows) != 2 || *snap.Windows[0].UsedPercent != 100 || snap.Windows[0].WindowMinutes != 300 {
		t.Fatalf("windows = %+v", snap.Windows)
	}
}

func TestProbeCodexRateLimits_UnavailablePreservesStatusWithoutZeroPercent(t *testing.T) {
	fixedNow := time.Date(2026, 12, 5, 5, 27, 0, 0, time.UTC)
	snap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
		Provider: "codex",
		HomeDir:  t.TempDir(),
		Env:      map[string]string{"CODEX_HOME": t.TempDir()},
		Now:      func() time.Time { return fixedNow },
		CodexRPCFn: func(_ context.Context, _ RateLimitProbeConfig) (json.RawMessage, error) {
			return nil, errors.New("codex rpc error (-32001): Not logged in")
		},
	})

	if snap.Availability != RateLimitAvailabilityUnavailable {
		t.Fatalf("availability = %q, want unavailable", snap.Availability)
	}
	if snap.UnavailableReason != "cli_not_logged_in" {
		t.Fatalf("reason = %q, want cli_not_logged_in", snap.UnavailableReason)
	}
	if len(snap.Windows) != 0 {
		t.Fatalf("windows = %+v, want empty (never fabricate 0%%)", snap.Windows)
	}
	if !snap.ObservedAt.Equal(fixedNow) {
		t.Fatalf("observed_at = %v, want %v", snap.ObservedAt, fixedNow)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeClaudeRateLimits_OAuthAndAPIKeyMode(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{
		"claudeAiOauth": {
			"accessToken": "oauth-secret-token",
			"accountUuid": "claude-acct-42"
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 5, 5, 30, 0, 0, time.UTC)
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer oauth-secret-token" {
				t.Fatalf("unexpected auth header")
			}
			if r.Header.Get("anthropic-beta") != claudeOAuthBetaHeader {
				t.Fatalf("missing anthropic-beta header")
			}
			body := `{"five_hour":{"utilization":32.5,"resets_at":"2026-12-05T10:30:00Z"},"seven_day":{"utilization":71.0,"resets_at":"2026-12-10T00:00:00Z"}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}

	snap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
		Provider:   "claude",
		HomeDir:    home,
		Env:        map[string]string{"CLAUDE_CONFIG_DIR": claudeDir},
		Now:        func() time.Time { return fixedNow },
		HTTPClient: client,
	})
	if snap.Availability != RateLimitAvailabilityAvailable || snap.Source != "claude-oauth" {
		t.Fatalf("claude snap = %+v", snap)
	}
	if len(snap.Windows) != 2 || *snap.Windows[0].UsedPercent != 32.5 || *snap.Windows[1].UsedPercent != 71.0 {
		t.Fatalf("claude windows = %+v", snap.Windows)
	}
	if !strings.HasPrefix(snap.PoolID, "claude:") {
		t.Fatalf("claude pool_id = %q", snap.PoolID)
	}

	// API-key-only mode must preserve unavailable without calling the OAuth API.
	apiKeySnap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
		Provider: "claude",
		HomeDir:  t.TempDir(),
		Env:      map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir(), "ANTHROPIC_API_KEY": "sk-ant-test"},
		Now:      func() time.Time { return fixedNow },
	})
	if apiKeySnap.Availability != RateLimitAvailabilityUnavailable || apiKeySnap.UnavailableReason != "api_key_mode" || len(apiKeySnap.Windows) != 0 {
		t.Fatalf("api key snap = %+v", apiKeySnap)
	}
}

func TestProbeUnsupportedAndAntigravityPreserveUnavailable(t *testing.T) {
	fixedNow := time.Date(2026, 12, 5, 5, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		provider string
		wantSrc  string
		wantWhy  string
	}{
		{provider: "antigravity", wantSrc: "antigravity-local", wantWhy: "local_probe_unavailable"},
		{provider: "qoder", wantSrc: "qoder", wantWhy: "provider_quota_api_unavailable"},
		{provider: "muse", wantSrc: "muse", wantWhy: "provider_quota_api_unavailable"},
	} {
		snap := ProbeProviderRateLimits(context.Background(), RateLimitProbeConfig{
			Provider: tc.provider,
			HomeDir:  t.TempDir(),
			Env:      map[string]string{},
			Now:      func() time.Time { return fixedNow },
		})
		if snap.Availability != RateLimitAvailabilityUnavailable || snap.UnavailableReason != tc.wantWhy || snap.Source != tc.wantSrc || len(snap.Windows) != 0 {
			t.Fatalf("%s snap = %+v", tc.provider, snap)
		}
	}
}
