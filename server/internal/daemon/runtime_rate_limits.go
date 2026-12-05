package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

const (
	defaultRuntimeRateLimitProbeInterval = 5 * time.Minute
	runtimeRateLimitPostTimeout          = 5 * time.Second
)

// runtimeRateLimitCollector coordinates proactive provider-level quota probing
// across registered runtimes on this daemon. Probing is deduplicated by
// provider+executable within a single refresh round so multiple workspaces
// sharing one local CLI only invoke `codex app-server` once per cycle.
type runtimeRateLimitCollector struct {
	probeFn func(context.Context, agent.RateLimitProbeConfig) agent.RateLimitSnapshot
	postFn  func(context.Context, string, agent.RateLimitSnapshot) error

	disabled atomic.Bool

	mu           sync.Mutex
	lastReported map[string]agent.RateLimitSnapshot
}

func newRuntimeRateLimitCollector(d *Daemon) *runtimeRateLimitCollector {
	return &runtimeRateLimitCollector{
		probeFn: agent.ProbeProviderRateLimits,
		postFn: func(ctx context.Context, runtimeID string, snap agent.RateLimitSnapshot) error {
			return d.client.ReportRuntimeRateLimits(ctx, runtimeID, snap)
		},
		lastReported: make(map[string]agent.RateLimitSnapshot),
	}
}

func (c *runtimeRateLimitCollector) probeAndReport(ctx context.Context, runtimeID string, cfg agent.RateLimitProbeConfig, force bool) bool {
	if c.disabled.Load() {
		return false
	}
	snap := c.probeFn(ctx, cfg)
	if snap.ObservedAt.IsZero() {
		snap.ObservedAt = time.Now().UTC()
	}

	c.mu.Lock()
	prev, hadPrev := c.lastReported[runtimeID]
	c.mu.Unlock()
	if !force && hadPrev && rateLimitSnapshotsEqual(snap, prev) {
		return true
	}

	postCtx, cancel := context.WithTimeout(ctx, runtimeRateLimitPostTimeout)
	defer cancel()
	err := c.postFn(postCtx, runtimeID, snap)
	if err == nil {
		c.mu.Lock()
		c.lastReported[runtimeID] = snap
		c.mu.Unlock()
		return true
	}
	var reqErr *requestError
	if errors.As(err, &reqErr) && (reqErr.StatusCode == http.StatusNotFound || reqErr.StatusCode == http.StatusMethodNotAllowed) {
		c.disabled.Store(true)
		return false
	}
	return false
}

// rateLimitProbeLoop periodically probes each registered local runtime's real
// provider quota (e.g. Codex `account/rateLimits/read`, Claude OAuth usage,
// Antigravity local probe) and publishes both real windows and explicit
// unavailable statuses to the server.
func (d *Daemon) rateLimitProbeLoop(ctx context.Context) {
	if d.runtimeSet == nil {
		return
	}
	collector := newRuntimeRateLimitCollector(d)
	runtimeSetCh, unsubscribe := d.runtimeSet.Subscribe()
	defer unsubscribe()

	runPass := func(force bool) {
		if collector.disabled.Load() {
			return
		}
		for _, rid := range d.allRuntimeIDs() {
			if ctx.Err() != nil || collector.disabled.Load() {
				return
			}
			rt := d.findRuntime(rid)
			if rt == nil {
				continue
			}
			cfg := d.buildRateLimitProbeConfig(ctx, *rt)
			collector.probeAndReport(ctx, rid, cfg, force)
		}
	}

	// Initial pass shortly after startup so idle runtimes publish real quota
	// windows or explicit unavailable status without waiting for a task run.
	runPass(true)

	ticker := time.NewTicker(defaultRuntimeRateLimitProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-runtimeSetCh:
			runPass(false)
		case <-ticker.C:
			runPass(true)
		}
	}
}

func (d *Daemon) buildRateLimitProbeConfig(ctx context.Context, rt Runtime) agent.RateLimitProbeConfig {
	cfg := agent.RateLimitProbeConfig{
		Provider: strings.ToLower(strings.TrimSpace(rt.Provider)),
	}
	if rt.ProfileID != "" {
		if spec, ok := d.resolveCustomProfileLaunchForRuntime(ctx, rt.ID); ok {
			cfg.BinaryPath = spec.path
			cfg.ExtraArgs = append([]string(nil), spec.fixedArgs...)
			if spec.runtimeType != "" {
				cfg.Provider = strings.ToLower(strings.TrimSpace(spec.runtimeType))
			}
		}
	}
	if cfg.BinaryPath == "" {
		if agents := d.agents(); agents != nil {
			if entry, ok := agents[cfg.Provider]; ok && entry.Path != "" {
				cfg.BinaryPath = entry.Path
			}
		}
	}
	return cfg
}
