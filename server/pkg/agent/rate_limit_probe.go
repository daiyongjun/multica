package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultRateLimitProbeTimeout = 10 * time.Second
	claudeOAuthUsageEndpoint     = "https://api.anthropic.com/api/oauth/usage"
	claudeOAuthBetaHeader        = "oauth-2025-04-20"
)

// RateLimitProbeConfig controls one provider-specific quota probe on the
// runtime host. Hooks (CodexRPCFn, HTTPClient, etc.) let unit tests exercise
// each provider path deterministically without spawning live CLIs or hitting
// external networks.
type RateLimitProbeConfig struct {
	Provider   string
	BinaryPath string
	ExtraArgs  []string
	Env        map[string]string
	HomeDir    string
	Timeout    time.Duration
	Now        func() time.Time
	HTTPClient *http.Client

	// Optional test/override hooks for provider probes.
	CodexRPCFn         func(ctx context.Context, cfg RateLimitProbeConfig) (json.RawMessage, error)
	AntigravityProbeFn func(ctx context.Context, cfg RateLimitProbeConfig) (RateLimitSnapshot, error)
}

// ProbeProviderRateLimits collects the current quota snapshot for a local
// provider runtime following CodexBar's per-provider acquisition model:
//
//   - codex: prioritize the signed-in local CLI (`codex app-server` RPC
//     `account/rateLimits/read`), paired with a hashed PoolID from local auth
//     metadata so runtimes sharing an account are recognized as one pool.
//   - claude: use Claude Code's OAuth usage endpoint when local OAuth
//     credentials exist (falling back to unavailable in API-key mode or when
//     credentials are absent; active runs also stream `rate_limit_event`).
//   - antigravity: bounded local probe respecting AGY_CLI_DISABLE_AUTO_UPDATE=true,
//     preserving explicit unavailable status when local probe is not exposed.
//   - other providers (qoder, muse, gemini, etc.): preserve explicit
//     unavailable status + timestamp without fabricating 0%.
func ProbeProviderRateLimits(ctx context.Context, cfg RateLimitProbeConfig) RateLimitSnapshot {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultRateLimitProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	switch provider {
	case "codex":
		return probeCodexRateLimits(probeCtx, cfg, now)
	case "claude":
		return probeClaudeRateLimits(probeCtx, cfg, now)
	case "antigravity":
		return probeAntigravityRateLimits(probeCtx, cfg, now)
	default:
		return unavailableSnapshot(provider, providerPoolID(provider, cfg.HomeDir, cfg.Env), "provider_quota_api_unavailable", now)
	}
}

func unavailableSnapshot(source, poolID, reason string, now time.Time) RateLimitSnapshot {
	if reason == "" {
		reason = "probe_unavailable"
	}
	return RateLimitSnapshot{
		Windows:           []RateLimitWindow{},
		Availability:      RateLimitAvailabilityUnavailable,
		UnavailableReason: reason,
		Source:            source,
		PoolID:            poolID,
		ObservedAt:        now.UTC(),
	}
}

// DeriveRateLimitStatus computes the overall snapshot verdict from active
// (non-reset) windows when the provider does not emit an explicit verdict.
func DeriveRateLimitStatus(windows []RateLimitWindow, credits *RateLimitCredits, now time.Time) string {
	hasCreditsFallback := credits != nil && (credits.Unlimited || credits.HasCredits)
	status := ""
	for _, w := range windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			continue
		}
		if w.Status == RateLimitStatusRejected || (w.UsedPercent != nil && *w.UsedPercent >= 100) {
			if !hasCreditsFallback {
				return RateLimitStatusRejected
			}
			if status == "" {
				status = RateLimitStatusWarning
			}
			continue
		}
		if w.Status == RateLimitStatusWarning || (w.UsedPercent != nil && *w.UsedPercent >= 80) {
			if status == "" || status == RateLimitStatusAllowed {
				status = RateLimitStatusWarning
			}
			continue
		}
		if status == "" {
			status = RateLimitStatusAllowed
		}
	}
	return status
}

// --- Codex (`codex app-server` -> `account/rateLimits/read`) ---------------

func probeCodexRateLimits(ctx context.Context, cfg RateLimitProbeConfig, now time.Time) RateLimitSnapshot {
	poolID := CodexPoolID(cfg.HomeDir, cfg.Env)

	rpcFn := cfg.CodexRPCFn
	if rpcFn == nil {
		rpcFn = readCodexAppServerRateLimits
	}
	raw, err := rpcFn(ctx, cfg)
	if err != nil {
		return unavailableSnapshot("codex-cli", poolID, classifyCodexProbeError(err), now)
	}
	snap, ok := ParseCodexRateLimitsReadResult(raw, now)
	if !ok {
		return unavailableSnapshot("codex-cli", poolID, "empty_rate_limit_response", now)
	}
	snap.Availability = RateLimitAvailabilityAvailable
	snap.Source = "codex-cli"
	if snap.PoolID == "" {
		snap.PoolID = poolID
	}
	if snap.Status == "" {
		snap.Status = DeriveRateLimitStatus(snap.Windows, snap.Credits, now)
	}
	return snap
}

func classifyCodexProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "cli_not_installed"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "not logged in"),
		strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "login required"),
		strings.Contains(lower, "missing auth"),
		strings.Contains(lower, "401"):
		return "cli_not_logged_in"
	case strings.Contains(lower, "method not found"),
		strings.Contains(lower, "unsupported"):
		return "rpc_method_unsupported"
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(lower, "deadline exceeded"), strings.Contains(lower, "timeout"):
		return "probe_timeout"
	default:
		return "cli_probe_failed"
	}
}

// ParseCodexRateLimitsReadResult parses the JSON-RPC `result` returned by
// `codex app-server`'s `account/rateLimits/read` method. It accepts:
//   - {"rateLimits": {...}, "rateLimitsByLimitId": {"codex": {...}}}
//   - {"primary": ..., "secondary": ..., "credits": ..., "planType": ...}
func ParseCodexRateLimitsReadResult(raw json.RawMessage, now time.Time) (RateLimitSnapshot, bool) {
	if len(raw) == 0 {
		return RateLimitSnapshot{}, false
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return RateLimitSnapshot{}, false
	}

	var update rateLimitUpdate
	var ok bool
	if _, hasRateLimits := envelope["rateLimits"]; hasRateLimits {
		update, ok = parseCodexRateLimitsUpdated(envelope)
	}
	if !ok {
		if byID, exists := envelope["rateLimitsByLimitId"].(map[string]any); exists {
			if mainBucket, found := byID[codexMainRateLimitID]; found && mainBucket != nil {
				update, ok = parseCodexRateLimitsUpdated(map[string]any{"rateLimits": mainBucket})
			}
			if !ok {
				// Deterministic fallback if the main bucket uses a different key.
				keys := make([]string, 0, len(byID))
				for k := range byID {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					if v := byID[k]; v != nil {
						if u, parsed := parseCodexRateLimitsUpdated(map[string]any{"rateLimits": v}); parsed {
							update, ok = u, true
							break
						}
					}
				}
			}
		}
	}
	if !ok {
		// Top-level codexRateLimitSnapshot without wrapper.
		update, ok = parseCodexRateLimitsUpdated(map[string]any{"rateLimits": envelope})
	}
	if !ok || len(update.windows) == 0 {
		return RateLimitSnapshot{}, false
	}

	sortRateLimitWindows(update.windows)
	snap := RateLimitSnapshot{
		PlanType:     update.planType,
		Status:       update.status,
		Windows:      update.windows,
		Credits:      update.credits,
		Availability: RateLimitAvailabilityAvailable,
		Source:       "codex-cli",
		ObservedAt:   now.UTC(),
	}
	if snap.Status == "" {
		snap.Status = DeriveRateLimitStatus(snap.Windows, snap.Credits, now)
	}
	return snap, true
}

func sortRateLimitWindows(windows []RateLimitWindow) {
	sort.SliceStable(windows, func(i, j int) bool {
		a, b := windows[i], windows[j]
		if rateLimitWindowOrder[a.Kind] != rateLimitWindowOrder[b.Kind] {
			return rateLimitWindowOrder[a.Kind] < rateLimitWindowOrder[b.Kind]
		}
		return a.WindowMinutes < b.WindowMinutes
	})
}

// readCodexAppServerRateLimits spawns the signed-in local `codex app-server`
// over stdio, performs JSON-RPC initialize + `account/rateLimits/read`, and
// tears down the subprocess cleanly.
func readCodexAppServerRateLimits(ctx context.Context, cfg RateLimitProbeConfig) (json.RawMessage, error) {
	binary := strings.TrimSpace(cfg.BinaryPath)
	if binary == "" {
		resolved, err := exec.LookPath("codex")
		if err != nil {
			return nil, err
		}
		binary = resolved
	}
	args := make([]string, 0, len(cfg.ExtraArgs)+3)
	args = append(args, cfg.ExtraArgs...)
	args = append(args, "app-server", "--listen", "stdio://")

	cmd := exec.CommandContext(ctx, binary, args...)
	if len(cfg.Env) > 0 {
		env := os.Environ()
		for k, v := range cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("codex stdout pipe: %w", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start codex app-server: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	writeRPC := func(payload map[string]any) error {
		b, merr := json.Marshal(payload)
		if merr != nil {
			return merr
		}
		b = append(b, '\n')
		_, werr := stdin.Write(b)
		return werr
	}

	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"clientInfo": map[string]any{
				"name":    "thinking-runtime-quota",
				"version": "1.0.0",
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("codex initialize write: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	readResponseByID := func(targetID int) (json.RawMessage, error) {
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}
			var numericID int
			if len(msg.ID) == 0 || json.Unmarshal(msg.ID, &numericID) != nil || numericID != targetID {
				continue
			}
			if msg.Error != nil {
				return nil, fmt.Errorf("codex rpc error (%d): %s", msg.Error.Code, msg.Error.Message)
			}
			return msg.Result, nil
		}
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("read codex stdout: %w", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tail := strings.TrimSpace(stderrBuf.String())
		if tail != "" {
			return nil, fmt.Errorf("codex exited before rpc response: %s", tail)
		}
		return nil, errors.New("codex exited before rpc response")
	}

	if _, err := readResponseByID(1); err != nil {
		return nil, err
	}
	_ = writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"method":  "initialized",
		"params":  map[string]any{},
	})
	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "account/rateLimits/read",
		"params":  map[string]any{},
	}); err != nil {
		return nil, fmt.Errorf("codex rateLimits/read write: %w", err)
	}
	return readResponseByID(2)
}

// --- Claude (CodexBar OAuth usage API strategy) ----------------------------

func probeClaudeRateLimits(ctx context.Context, cfg RateLimitProbeConfig, now time.Time) RateLimitSnapshot {
	creds, poolID, apiKeyOnly := loadClaudeOAuthCredentials(cfg.HomeDir, cfg.Env)
	if creds == "" {
		reason := "cli_not_logged_in"
		if apiKeyOnly {
			reason = "api_key_mode"
		}
		return unavailableSnapshot("claude-oauth", poolID, reason, now)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRateLimitProbeTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeOAuthUsageEndpoint, nil)
	if err != nil {
		return unavailableSnapshot("claude-oauth", poolID, "probe_failed", now)
	}
	req.Header.Set("Authorization", "Bearer "+creds)
	req.Header.Set("anthropic-beta", claudeOAuthBetaHeader)
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return unavailableSnapshot("claude-oauth", poolID, "oauth_probe_failed", now)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return unavailableSnapshot("claude-oauth", poolID, "oauth_unauthorized", now)
	}
	if resp.StatusCode != http.StatusOK {
		return unavailableSnapshot("claude-oauth", poolID, fmt.Sprintf("oauth_http_%d", resp.StatusCode), now)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		return unavailableSnapshot("claude-oauth", poolID, "oauth_read_failed", now)
	}
	snap, ok := ParseClaudeOAuthUsageResponse(body, now)
	if !ok {
		return unavailableSnapshot("claude-oauth", poolID, "empty_rate_limit_response", now)
	}
	snap.Availability = RateLimitAvailabilityAvailable
	snap.Source = "claude-oauth"
	snap.PoolID = poolID
	return snap
}

// ParseClaudeOAuthUsageResponse parses Anthropic's `/api/oauth/usage` payload.
func ParseClaudeOAuthUsageResponse(raw []byte, now time.Time) (RateLimitSnapshot, bool) {
	if len(raw) == 0 {
		return RateLimitSnapshot{}, false
	}
	var payload map[string]struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    *string  `json:"resets_at"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return RateLimitSnapshot{}, false
	}

	windowMap := map[string]RateLimitWindow{}
	addBucket := func(key, canonicalName string) {
		entry, ok := payload[key]
		if !ok || entry.Utilization == nil {
			return
		}
		kind, minutes, valid := claudeRateLimitKind(canonicalName)
		if !valid {
			return
		}
		if _, already := windowMap[kind]; already {
			return
		}
		usedVal := *entry.Utilization
		if usedVal > 0 && usedVal <= 1.0 {
			// Accept fractional 0..1 representations as well as 0..100 percentages.
			usedVal *= 100
		}
		used := finitePercent(usedVal)
		if used == nil {
			return
		}
		var resetsAt *time.Time
		if entry.ResetsAt != nil && strings.TrimSpace(*entry.ResetsAt) != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*entry.ResetsAt)); err == nil {
				u := parsed.UTC()
				resetsAt = &u
			} else if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*entry.ResetsAt)); err == nil {
				u := parsed.UTC()
				resetsAt = &u
			}
		}
		status := RateLimitStatusAllowed
		if *used >= 100 {
			status = RateLimitStatusRejected
		} else if *used >= 80 {
			status = RateLimitStatusWarning
		}
		windowMap[kind] = RateLimitWindow{
			Kind:          kind,
			UsedPercent:   used,
			WindowMinutes: minutes,
			ResetsAt:      resetsAt,
			Status:        status,
		}
	}

	addBucket("five_hour", "five_hour")
	addBucket("seven_day", "seven_day")
	addBucket("seven_day_oauth_apps", "seven_day")
	addBucket("seven_day_opus", "seven_day_opus")
	addBucket("seven_day_sonnet", "seven_day_sonnet")

	if len(windowMap) == 0 {
		return RateLimitSnapshot{}, false
	}
	windows := make([]RateLimitWindow, 0, len(windowMap))
	for _, w := range windowMap {
		windows = append(windows, w)
	}
	sortRateLimitWindows(windows)
	return RateLimitSnapshot{
		Status:       DeriveRateLimitStatus(windows, nil, now),
		Windows:      windows,
		Availability: RateLimitAvailabilityAvailable,
		Source:       "claude-oauth",
		ObservedAt:   now.UTC(),
	}, true
}

// --- Antigravity (CodexBar local probe strategy) ---------------------------

func probeAntigravityRateLimits(ctx context.Context, cfg RateLimitProbeConfig, now time.Time) RateLimitSnapshot {
	poolID := providerPoolID("antigravity", cfg.HomeDir, cfg.Env)
	if cfg.AntigravityProbeFn != nil {
		snap, err := cfg.AntigravityProbeFn(ctx, cfg)
		if err != nil {
			return unavailableSnapshot("antigravity-local", poolID, "local_probe_unavailable", now)
		}
		if snap.ObservedAt.IsZero() {
			snap.ObservedAt = now.UTC()
		}
		if snap.Source == "" {
			snap.Source = "antigravity-local"
		}
		if snap.PoolID == "" {
			snap.PoolID = poolID
		}
		if len(snap.Windows) == 0 {
			if snap.Availability == "" {
				snap.Availability = RateLimitAvailabilityUnavailable
			}
			if snap.UnavailableReason == "" {
				snap.UnavailableReason = "local_probe_unavailable"
			}
			return snap
		}
		snap.Availability = RateLimitAvailabilityAvailable
		if snap.Status == "" {
			snap.Status = DeriveRateLimitStatus(snap.Windows, snap.Credits, now)
		}
		return snap
	}
	// Per CodexBar docs/antigravity.md, agy >= 1.2.2 rejects unauthenticated local
	// HTTP requests with 401 missing CSRF token and does not expose the token;
	// preserve an explicit unavailable state instead of spawning auto-updates
	// or fabricating 0%.
	return unavailableSnapshot("antigravity-local", poolID, "local_probe_unavailable", now)
}

// --- Privacy-preserving quota pool fingerprinting --------------------------

// CodexPoolID derives a privacy-preserving hashed pool identifier from the
// local Codex auth file (`$CODEX_HOME/auth.json` or `~/.codex/auth.json`).
// Two runtimes signed into the same ChatGPT/OpenAI account produce the same
// PoolID without leaking emails, user IDs, or tokens.
func CodexPoolID(homeDir string, env map[string]string) string {
	codexHome := lookupEnvMap(env, "CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(resolveHomeDir(homeDir), ".codex")
	}
	raw, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		OpenAIAPIKey string `json:"OPENAI_API_KEY"`
		Tokens       *struct {
			AccountID string `json:"account_id"`
			IDToken   string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	var key string
	if doc.Tokens != nil {
		if id := strings.TrimSpace(doc.Tokens.AccountID); id != "" {
			key = "account:" + id
		} else if sub := extractJWTAccountIdentity(doc.Tokens.IDToken); sub != "" {
			key = "jwt:" + sub
		}
	}
	if key == "" && strings.TrimSpace(doc.OpenAIAPIKey) != "" {
		key = "apikey:" + strings.TrimSpace(doc.OpenAIAPIKey)
	}
	if key == "" {
		return ""
	}
	return formatPoolHash("codex", key)
}

func loadClaudeOAuthCredentials(homeDir string, env map[string]string) (accessToken, poolID string, apiKeyOnly bool) {
	configDir := lookupEnvMap(env, "CLAUDE_CONFIG_DIR")
	if configDir == "" {
		configDir = filepath.Join(resolveHomeDir(homeDir), ".claude")
	}
	raw, err := os.ReadFile(filepath.Join(configDir, ".credentials.json"))
	if err == nil {
		var doc struct {
			ClaudeAIOAuth *struct {
				AccessToken      string `json:"accessToken"`
				SubscriptionType string `json:"subscriptionType"`
				AccountUUID      string `json:"accountUuid"`
				OrganizationUUID string `json:"organizationUuid"`
			} `json:"claudeAiOauth"`
		}
		if json.Unmarshal(raw, &doc) == nil && doc.ClaudeAIOAuth != nil {
			token := strings.TrimSpace(doc.ClaudeAIOAuth.AccessToken)
			idSeed := strings.TrimSpace(doc.ClaudeAIOAuth.AccountUUID)
			if idSeed == "" {
				idSeed = strings.TrimSpace(doc.ClaudeAIOAuth.OrganizationUUID)
			}
			if idSeed == "" && token != "" {
				idSeed = token
			}
			if idSeed != "" {
				poolID = formatPoolHash("claude", idSeed)
			}
			if token != "" {
				return token, poolID, false
			}
		}
	}
	if apiKey := strings.TrimSpace(lookupEnvMap(env, "ANTHROPIC_API_KEY")); apiKey != "" {
		return "", formatPoolHash("claude", "apikey:"+apiKey), true
	}
	return "", poolID, false
}

func providerPoolID(provider, homeDir string, env map[string]string) string {
	switch provider {
	case "codex":
		return CodexPoolID(homeDir, env)
	case "claude":
		_, poolID, _ := loadClaudeOAuthCredentials(homeDir, env)
		return poolID
	case "antigravity":
		base := resolveHomeDir(homeDir)
		for _, rel := range []string{
			filepath.Join(".gemini", "antigravity-cli", "account.json"),
			filepath.Join(".gemini", "antigravity", "account.json"),
			filepath.Join(".antigravity", "account.json"),
		} {
			raw, err := os.ReadFile(filepath.Join(base, rel))
			if err != nil {
				continue
			}
			var doc map[string]any
			if json.Unmarshal(raw, &doc) != nil {
				continue
			}
			for _, field := range []string{"account_id", "accountId", "sub", "email", "user_id"} {
				if s, ok := doc[field].(string); ok && strings.TrimSpace(s) != "" {
					return formatPoolHash("antigravity", strings.ToLower(strings.TrimSpace(s)))
				}
			}
		}
		return ""
	default:
		return ""
	}
}

func extractJWTAccountIdentity(jwt string) string {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return ""
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return ""
	}
	if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
		if id, ok := auth["chatgpt_account_id"].(string); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	for _, k := range []string{"sub", "email"} {
		if s, ok := claims[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func formatPoolHash(provider, seed string) string {
	sum := sha256.Sum256([]byte(provider + "\x00" + seed))
	return provider + ":" + hex.EncodeToString(sum[:6])
}

func lookupEnvMap(env map[string]string, key string) string {
	if env != nil {
		if v, ok := env[key]; ok {
			return v
		}
	}
	return os.Getenv(key)
}

func resolveHomeDir(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	h, _ := os.UserHomeDir()
	return h
}
