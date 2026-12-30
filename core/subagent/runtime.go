// The subagent capability seam service (dsh SubagentRuntime, ctx service
// "subagents"): a named-provider registry plus a capability-validating
// asynchronous start API. Providers establish a child before returning its
// run, so fulfillment is the single publication and ownership-transfer
// boundary.
//
// Multiple providers coexist (the LLM adapter registry shape, not the
// single-service bash executor). Public operations express caller intent:
// Start returns one published owned one-shot run; StartContinuable,
// Followup, Interrupt, and SendMessage (continuation.go) operate the
// continuable children whose whole lifecycle the continuation manager
// owns.
package subagent

import (
	"context"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// Runtime is the ctx service "subagents" (dsh SubagentRuntime).
type Runtime struct {
	ctx *cordis.Context

	mu        sync.Mutex
	providers map[string]Provider
	order     []string // registration order (dsh insertion order)

	// continuations is the continuable-child manager (continuation.go).
	continuations *ContinuationManager
	// limits are the live delegation limits (the `subagent` section).
	limits *Limits
}

// NewRuntime creates the service bound to ctx.
func NewRuntime(ctx *cordis.Context) *Runtime {
	r := &Runtime{ctx: ctx, providers: map[string]Provider{}, limits: newLimits(nil)}
	r.continuations = NewContinuationManager(ctx, r)
	r.continuations.maxActive = func() int { return r.limits.MaxActiveSubagents() }
	return r
}

// ---- continuable-child operations (delegated to the continuation
// manager; dsh SubagentRuntime methods) ----

// StartContinuable establishes one durable continuable child and delivers
// its initial prompt (dsh startContinuable).
func (r *Runtime) StartContinuable(spec *ContinuableStartSpec) (ContinuableStart, error) {
	return r.continuations.StartContinuable(spec)
}

// Followup delivers one later message to a continuable child as its next
// FIFO turn (dsh followup).
func (r *Runtime) Followup(parent agent.Agent, childID string, content []llm.ContentBlock, options SubagentFollowupOptions) (string, error) {
	return r.continuations.Followup(parent, childID, content, options)
}

// Interrupt interrupts one live continuable child's current turn under a
// human parent address or an exact live ancestor Agent (dsh interrupt).
func (r *Runtime) Interrupt(targetSessionID string, authority SubagentInterruptAuthority) error {
	return r.continuations.Interrupt(targetSessionID, authority)
}

// SendMessage delivers one model-authored message between adjacent Agents:
// to a direct continuable child or to the sender's direct parent (dsh
// sendMessage). Both directions steer.
func (r *Runtime) SendMessage(sender agent.Agent, targetID string, content []llm.ContentBlock, signal context.Context) (string, error) {
	return r.continuations.SendMessage(sender, targetID, content, signal)
}

// Drain closes continuable admission and releases every live Activation
// forest child-first (dsh SubagentContinuationManager.drain — the manager
// teardown the serve shutdown path calls).
func (r *Runtime) Drain() error {
	return r.continuations.Drain()
}

// IsOwnedBy reports whether one live continuable Agent is owned by
// another live continuable Agent (dsh AgentRegistry.isOwnedBy — the API
// proxy's ownership fence).
func (r *Runtime) IsOwnedBy(agentID, ownerID string) bool {
	return r.continuations.isOwnedBy(agentID, ownerID)
}

// DrainDescendants stops the continuable descendants of exact live
// host-owned parents (dsh drainContinuableDescendants).
func (r *Runtime) DrainDescendants(parents []agent.Agent) error {
	return r.continuations.DrainDescendants(parents)
}

// ---- continuation host (dsh ContinuationHost) ----

// prepareContinuable resolves one provider's detached continuable-creation
// contribution, or rejects when the provider is unknown or lacks the
// capability (dsh SubagentRuntime.prepareContinuable).
func (r *Runtime) prepareContinuable(name string, req *ContinuableCreateRequest) (ContinuableCreateSpec, error) {
	provider, err := r.expectProvider(name)
	if err != nil {
		return ContinuableCreateSpec{}, err
	}
	capable, ok := provider.(ContinuableProvider)
	if !ok {
		return ContinuableCreateSpec{}, newSubagentError(ErrUnsupportedCapability,
			fmt.Sprintf("subagent provider %q does not support continuable children (no prepareContinuable capability)", provider.Name()))
	}
	return capable.PrepareContinuable(req)
}

// observeActivation builds the lifecycle observer for one continuable
// Activation's residency epoch (dsh SubagentRuntime.observeActivation).
func (r *Runtime) observeActivation(provider, childID string, parent agent.Agent) *activationObserver {
	return newActivationObserver(r, provider, childID, parent)
}

// emitRunStart dispatches one start edge keyed by the delegating parent's
// scope (dsh createLifecycleEmitter).
func (r *Runtime) emitRunStart(info RunInfo, parent agent.Agent) {
	r.emitContained(func() {
		cordis.EmitScoped(parent.Ctx(), RunStart, parent.Ctx().ScopeFilter("agents"), info)
	})
}

// emitRunEnd dispatches one terminal edge to the same scoped audience as
// the paired start edge.
func (r *Runtime) emitRunEnd(end RunEndInfo, parent agent.Agent) {
	r.emitContained(func() {
		cordis.EmitScoped(parent.Ctx(), RunEnd, parent.Ctx().ScopeFilter("agents"), end)
	})
}

// RegisterProvider registers a provider under its name (dsh
// registerProvider). Registration is effect-scoped; removing a provider
// blocks new starts but does not revoke runs that were already returned to
// their holders. A duplicate name fails loud (DUPLICATE_PROVIDER).
func (r *Runtime) RegisterProvider(provider Provider) (func(), error) {
	r.mu.Lock()
	if _, dup := r.providers[provider.Name()]; dup {
		r.mu.Unlock()
		return nil, newSubagentError(ErrDuplicateProvider,
			fmt.Sprintf("a subagent provider named %q is already registered", provider.Name()))
	}
	r.providers[provider.Name()] = provider
	r.order = append(r.order, provider.Name())
	r.mu.Unlock()
	// 注册后广播（dsh 注册语义：失败回滚 + fail-loud；Go 侧广播本身被
	// 批量包含，见 emitContained）。
	r.emitContained(func() {
		cordis.Emit(r.ctx, ProviderAdded, provider)
	})
	return func() {
		r.mu.Lock()
		if _, ok := r.providers[provider.Name()]; !ok {
			r.mu.Unlock()
			return
		}
		delete(r.providers, provider.Name())
		for i, name := range r.order {
			if name == provider.Name() {
				r.order = append(r.order[:i], r.order[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
		r.emitContained(func() {
			cordis.Emit(r.ctx, ProviderRemoved, provider.Name())
		})
	}, nil
}

// GetProvider looks up a provider by name.
func (r *Runtime) GetProvider(name string) (Provider, bool) {
	r.mu.Lock()
	p, ok := r.providers[name]
	r.mu.Unlock()
	return p, ok
}

// List returns the registered provider names in insertion order.
func (r *Runtime) List() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// Start establishes a published child on the named provider (dsh
// SubagentRuntime.start). Capability and semantic checks run before
// delegation. Provider ownership lasts until its Start fulfills; a failure
// therefore has no run for the caller to dispose and emits no run
// lifecycle events. Post-publication turn and infrastructure failures
// settle through the returned run.
func (r *Runtime) Start(name string, req *StartRequest) (*Run, error) {
	provider, err := r.expectProvider(name)
	if err != nil {
		return nil, err
	}
	if err := assertCapabilities(provider, req); err != nil {
		return nil, err
	}
	if err := AssertMaxDepth(req.MaxDepth); err != nil {
		return nil, err
	}
	if req.OutputSchema != nil {
		if err := tools.AssertObjectJsonSchema(req.OutputSchema); err != nil {
			return nil, err
		}
	}
	descriptor, err := SnapshotDescriptor(DescriptorData{
		Version:  SubagentDescriptorVersion,
		Mode:     DescriptorModeOneShot,
		Provider: name,
		Label:    req.Label,
	})
	if err != nil {
		return nil, err
	}
	run, err := provider.Start(&ResolvedStartRequest{StartRequest: *req, Descriptor: descriptor})
	if err != nil {
		return nil, err
	}
	if run.LocalAgent != nil && req.Parent != nil {
		// dsh start: the published local child enters its parent's catalog.
		EstablishCatalogChild(req.Parent.Session(), run.LocalAgent.Session().Header(), DescriptorModeOneShot, req.Label)
	}
	return observeRun(r, provider.Name(), req.Parent, run), nil
}

// expectProvider looks up a provider for dispatch or fails loud (dsh
// expectProvider).
func (r *Runtime) expectProvider(name string) (Provider, error) {
	r.mu.Lock()
	provider, ok := r.providers[name]
	r.mu.Unlock()
	if !ok {
		return nil, newSubagentError(ErrNoProvider, fmt.Sprintf("no subagent provider registered for %q", name))
	}
	return provider, nil
}

// assertCapabilities rejects the first requested capability that the
// provider lacks (dsh assertCapabilities — fail loud, no silent
// degradation).
func assertCapabilities(provider Provider, req *StartRequest) error {
	caps := provider.Capabilities()
	needs := []struct {
		when bool
		cap  string
	}{
		{req.OutputSchema != nil, "outputSchema"},
		{req.MaxDepth != nil, "depthLimit"},
		{req.ToolFilter != nil, "toolFilter"},
		{req.Persona != "", "persona"},
	}
	for _, need := range needs {
		if !need.when {
			continue
		}
		has := need.cap == "outputSchema" && caps.OutputSchema ||
			need.cap == "depthLimit" && caps.DepthLimit ||
			need.cap == "toolFilter" && caps.ToolFilter ||
			need.cap == "persona" && caps.Persona
		if !has {
			return newSubagentError(ErrUnsupportedCapability,
				fmt.Sprintf("subagent provider %q does not support the %q capability", provider.Name(), need.cap))
		}
	}
	return nil
}

// emitContained dispatches one lifecycle emission with whole-batch panic
// containment (dsh createLifecycleEmitter contains each listener
// individually; gocordis exposes per-listener containment only for
// internal/ events, so the Go adaptation contains the batch — documented
// in docs/migration.md §11.2).
func (r *Runtime) emitContained(emit func()) {
	defer func() {
		if p := recover(); p != nil {
			r.ctx.Logger().Warn("subagent lifecycle listener panicked", "panic", fmt.Sprint(p))
		}
	}()
	emit()
}

// observeRun emits the start/end lifecycle pair for one accepted one-shot
// run (dsh observeRun). The terminal observer is attached before the start
// emission, preserving start → end.
func observeRun(r *Runtime, provider string, parent agent.Agent, run *Run) *Run {
	info := RunInfo{
		RunID:    run.ID,
		Provider: provider,
		ID:       run.ID,
		Local:    run.LocalAgent != nil,
	}
	go func() {
		result := run.Result()
		end := RunEndInfo{
			RunID:      info.RunID,
			Provider:   info.Provider,
			ID:         info.ID,
			Local:      info.Local,
			StopReason: result.StopReason,
		}
		if result.StopReason == "" {
			end.StopReason = StopReasonError
		}
		if len(result.Output) > 0 {
			end.LastAssistantMessage = result.Output
		}
		r.emitContained(func() {
			cordis.EmitScoped(parent.Ctx(), RunEnd, parent.Ctx().ScopeFilter("agents"), end)
		})
	}()
	r.emitContained(func() {
		cordis.EmitScoped(parent.Ctx(), RunStart, parent.Ctx().ScopeFilter("agents"), info)
	})
	return run
}

// RunInfo identity: a local run's run id IS the child session id (dsh
// contract), so observeRun reuses run.ID for both fields.

func init() { loader.Register("subagent", Plugin()) }

// Plugin provides the subagents service (dsh: SubagentRuntime extends
// Service, static inject = ['agents','sessions'] — the optional
// sandboxPolicy/approval/sessionPersistence services resolve
// opportunistically through ctx.Get, the documented dsh pattern).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "subagent",
		Inject: []string{"agents", "sessions"},
		Apply: func(ctx *cordis.Context, config any) error {
			if _, ok := ctx.Get("agents"); !ok {
				return fmt.Errorf("subagent: agents service missing")
			}
			if _, ok := ctx.Get("sessions"); !ok {
				return fmt.Errorf("subagent: sessions service missing")
			}
			r := NewRuntime(ctx)
			r.limits = newLimits(config)
			if err := r.limits.install(ctx); err != nil {
				return err
			}
			_, err := ctx.Provide("subagents", r, nil)
			return err
		},
	}
}
