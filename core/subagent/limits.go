package subagent

import (
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// Delegation limits (dsh SubagentRuntime.Config, both volatile): the
// default delegation depth for tools without an explicit limit, and the
// live children sharing one uninterrupted continuable parent chain.
const (
	SettingsNamespace         = "subagent"
	DefaultMaxDepth           = 1
	DefaultMaxActiveSubagents = 8
	// ErrActivationLimitReached is the dsh ACTIVATION_LIMIT_REACHED code.
	ErrActivationLimitReached = "ACTIVATION_LIMIT_REACHED"
)

// Limits is the live delegation-limit reader.
type Limits struct {
	mu        sync.Mutex
	maxDepth  int
	maxActive int
	scope     *settings.Scope
}

func newLimits(config any) *Limits {
	l := &Limits{maxDepth: DefaultMaxDepth, maxActive: DefaultMaxActiveSubagents}
	if m, ok := config.(map[string]any); ok {
		if n, ok := intSetting(m["maxDepth"]); ok && n >= 0 {
			l.maxDepth = n
		}
		if n, ok := intSetting(m["maxActiveSubagents"]); ok && n >= 1 {
			l.maxActive = n
		}
	}
	return l
}

// install registers the `subagent` settings section (the Subagent page's
// limits card) when a settings service is mounted; every read then
// follows the live section.
func (l *Limits) install(ctx *cordis.Context) error {
	svc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		return nil
	}
	scope, err := svc.Register(ctx, SettingsNamespace, settings.RegisterOptions{
		Base: map[string]any{
			"maxDepth":           l.maxDepth,
			"maxActiveSubagents": l.maxActive,
		},
		Applies:  "live",
		Schema:   settings.AnySettingsSchema(),
		Validate: validateLimits,
	})
	if err != nil {
		return fmt.Errorf("subagent: settings: %w", err)
	}
	l.mu.Lock()
	l.scope = scope
	l.mu.Unlock()
	return nil
}

func (l *Limits) read() (maxDepth, maxActive int) {
	l.mu.Lock()
	maxDepth, maxActive = l.maxDepth, l.maxActive
	scope := l.scope
	l.mu.Unlock()
	if scope == nil {
		return
	}
	v := scope.Get()
	if n, ok := intSetting(v["maxDepth"]); ok && n >= 0 {
		maxDepth = n
	}
	if n, ok := intSetting(v["maxActiveSubagents"]); ok && n >= 1 {
		maxActive = n
	}
	return
}

// MaxDepth is the current default delegation depth.
func (l *Limits) MaxDepth() int { d, _ := l.read(); return d }

// MaxActiveSubagents is the current active-child capacity.
func (l *Limits) MaxActiveSubagents() int { _, a := l.read(); return a }

// intSetting decodes an integral setting value (JSON float64 / YAML int).
func intSetting(raw any) (int, bool) {
	switch x := raw.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if x != float64(int64(x)) {
			return 0, false
		}
		return int(x), true
	}
	return 0, false
}

// validateLimits enforces the dsh schema: maxDepth an integer >= 0,
// maxActiveSubagents an integer >= 1.
func validateLimits(v map[string]any) error {
	if raw, ok := v["maxDepth"]; ok && raw != nil {
		if n, ok := intSetting(raw); !ok || n < 0 {
			return fmt.Errorf("subagent: maxDepth must be a non-negative integer")
		}
	}
	if raw, ok := v["maxActiveSubagents"]; ok && raw != nil {
		if n, ok := intSetting(raw); !ok || n < 1 {
			return fmt.Errorf("subagent: maxActiveSubagents must be an integer >= 1")
		}
	}
	return nil
}

// ResolveMaxDepth resolves a delegation tool's depth policy against the
// current user setting (dsh SubagentRuntime.resolveMaxDepth): an explicit
// tool limit wins; "provider-managed" returns nil (the provider owns
// depth); omission reads the live setting.
func (r *Runtime) ResolveMaxDepth(configured any) *int {
	switch v := configured.(type) {
	case string:
		if v == "provider-managed" {
			return nil
		}
	case int:
		return &v
	}
	d := r.limits.MaxDepth()
	return &d
}

// Limits exposes the live delegation limits.
func (r *Runtime) Limits() *Limits { return r.limits }

// activationPool is the process-local slot set shared through
// uninterrupted continuable parent links (dsh ActivationPool).
type activationPool struct {
	mu    sync.Mutex
	slots int
}

// reserve takes one slot or fails with the dsh limit error; the returned
// release is idempotent.
func (p *activationPool) reserve(capacity int) (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slots >= capacity {
		return nil, newSubagentError(ErrActivationLimitReached, fmt.Sprintf(
			"subagent limit reached (active child limit: %d); wait for an existing child to finish "+
				"or complete this work with the current agents", capacity))
	}
	p.slots++
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.slots--
			p.mu.Unlock()
		})
	}, nil
}
