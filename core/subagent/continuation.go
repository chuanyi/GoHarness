// The internal continuable-subagent manager (the Go port of
// dsh-subagent/continuation.ts): stable child ids, descriptor persistence,
// activation admission, the live ownership graph, cold resume, child-first
// disposal, and settlement delivery to the parent, behind ctx.subagents.
//
// A continuable child has one durable Session and at most one process-local
// Activation — one residency epoch for a reconstructed child Agent. An
// Activation is not a request, result, cancellation, or Task boundary: it
// may execute many FIFO turns and stays resident while descendants it
// created are still running. The Agent inbox is the only turn queue, so
// this manager owns residency while the Agent loop owns all turn ordering
// and execution. No continuable path creates a Task or an
// intermediate result-bearing wrapper.
//
// Go adaptations (docs/migration.md §11.2.3):
//   - the TS accepted-set / inbox-claimed tracking is omitted — the Go
//     Send is synchronous, so there is no accepted-but-unclaimed window;
//   - materialization is synchronous under the per-child lock, so the
//     drain barrier has no in-flight materialization set;
//   - disposal cancels top-down in one synchronous span (dispose opens the
//     transaction and cancels before spawning the release).
package subagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/llm/llm"
	"go-harness/util/crypto"
)

// ContinuableStartSpec is what a caller asks for when starting a
// continuable background child (dsh ContinuableStartSpec).
type ContinuableStartSpec struct {
	// Provider is the ctx.subagents provider whose continuable-creation
	// capability establishes the child.
	Provider string
	// Label is the initial delegation's short description, persisted as
	// the child's creation label.
	Label string
	// Request is the delegation request. The manager reserves the stable
	// child id, resolves the durable descriptor, and composes the child
	// itself.
	Request *StartRequest
	// Signal is caller cancellation, owning the operation only until
	// inbox acceptance.
	Signal context.Context
}

// ContinuableStart is the identity returned once a continuable child
// accepted its initial prompt (dsh ContinuableStart).
type ContinuableStart struct {
	ChildID   string
	MessageID string
}

// SubagentFollowupOptions are the options for following up with one
// continuable child (dsh SubagentFollowupOptions).
type SubagentFollowupOptions struct {
	// Source is the durable attribution retained on the delivered
	// message; it grants no authority.
	Source llm.Source
	// Signal is caller cancellation, owning the operation only until
	// inbox acceptance.
	Signal context.Context
	// Delivery is "queue" (a later turn, the default) or "steer" (the
	// running turn's nearest step; an idle child starts a turn).
	Delivery string
	// lead, when set, makes the delivery an adjacent-Agent message from
	// that agent (dsh createAgentMessage: a lead-in naming the sender).
	lead agent.Agent
}

// SubagentInterruptAuthority is the authority under which one interrupt
// request is admitted (dsh SubagentInterruptAuthority).
type SubagentInterruptAuthority struct {
	Kind            string      // user | ancestor
	ParentSessionID string      // kind = user
	Agent           agent.Agent // kind = ancestor
}

// activation is one residency epoch for a reconstructed continuable child
// Agent (dsh Activation).
type activation struct {
	childID string
	// parentSession is the durable direct parent, stored because
	// settlement delivery must resolve that parent after the child handle
	// is gone.
	parentSession string
	provider      string
	agent         agent.Agent
	// ancestry maps session id → the exact live Agent observed when this
	// Activation materialized (the TS WeakSet adaptation: exact identity
	// membership preserved by id).
	ancestry map[string]agent.Agent
	// ownedChildren blocks settlement while non-empty.
	ownedChildren map[string]bool
	observer      *activationObserver
	// announced reports whether any delivery was ever accepted: a
	// materialization rolled back before its first acceptance owes the
	// parent no settlement account.
	announced bool
	// disposalDone is the memoized disposal transaction: presence IS the
	// admission cutoff. Closed when the release completed; disposalErr
	// holds the release outcome after close.
	// Read it through closing(): the settlement watcher goroutine reads
	// it while Drain/dispose may be installing it.
	disposalMu   sync.Mutex
	disposalDone chan struct{}
	disposalErr  error
	// wakeCh is renewed whenever a settlement watcher must re-observe
	// quiescence.
	wakeMu sync.Mutex
	wakeCh chan struct{}
	// pool is the capacity shared with this Activation's continuable
	// ancestors and descendants; releaseSlot returns this epoch's slot
	// after its handle has finished disposal (dsh Activation.pool).
	pool        *activationPool
	releaseSlot func()
}

// closing returns the disposal transaction once it opened, else nil.
func (a *activation) closing() chan struct{} {
	a.disposalMu.Lock()
	defer a.disposalMu.Unlock()
	return a.disposalDone
}

// beginDisposal opens the disposal transaction once; ok reports whether
// this call opened it.
func (a *activation) beginDisposal() (done chan struct{}, ok bool) {
	a.disposalMu.Lock()
	defer a.disposalMu.Unlock()
	if a.disposalDone != nil {
		return a.disposalDone, false
	}
	a.disposalDone = make(chan struct{})
	return a.disposalDone, true
}

func (a *activation) wake() {
	a.wakeMu.Lock()
	close(a.wakeCh)
	a.wakeCh = make(chan struct{})
	a.wakeMu.Unlock()
}

func (a *activation) wakeC() chan struct{} {
	a.wakeMu.Lock()
	defer a.wakeMu.Unlock()
	return a.wakeCh
}

// continuationHost hooks the manager needs from the owning service (dsh
// ContinuationHost).
type continuationHost interface {
	prepareContinuable(name string, req *ContinuableCreateRequest) (ContinuableCreateSpec, error)
	observeActivation(provider, childID string, parent agent.Agent) *activationObserver
}

// ContinuationManager is the continuable-subagent orchestration service
// behind ctx.subagents (dsh SubagentContinuationManager).
type ContinuationManager struct {
	ctx *cordis.Context

	mu          sync.Mutex
	activations map[string]*activation
	// childLocks serializes each durable child's delivery, release, and
	// disposal (dsh ChildLock).
	childLocks map[string]*sync.Mutex
	// closingScopes keyed by exact root id; entries remain until that
	// exact root leaves the Agent registry.
	closingScopes map[string]map[string]agent.Agent
	draining      bool
	// Services captured at construction: a fiber teardown makes
	// ctx.GetAs unresolvable while an in-flight disposal still must
	// release its handles.
	registry    *agent.AgentRegistry
	persistence *persistence.Store

	host continuationHost
	// maxActive reads the live active-child capacity; rootPools holds the
	// pool of each exact root parent (dsh rootPool).
	maxActive func() int
	rootPools map[string]*activationPool
}

// NewContinuationManager builds the manager on the subagent service's
// context.
func NewContinuationManager(ctx *cordis.Context, host continuationHost) *ContinuationManager {
	m := &ContinuationManager{
		ctx:           ctx,
		activations:   map[string]*activation{},
		childLocks:    map[string]*sync.Mutex{},
		closingScopes: map[string]map[string]agent.Agent{},
		host:          host,
		maxActive:     func() int { return DefaultMaxActiveSubagents },
		rootPools:     map[string]*activationPool{},
	}
	m.registry, _ = cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	m.persistence, _ = cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
	// 精确根离开注册表时清理其关闭范围（dsh agent/disposed 清理）。
	_, _ = cordis.OnWithOptions(ctx, agent.AgentDisposed, cordis.ListenerOptions{Global: true}, func(p agent.DisposedPayload) {
		m.mu.Lock()
		delete(m.closingScopes, p.AgentID)
		delete(m.rootPools, p.AgentID)
		m.mu.Unlock()
	})
	return m
}

func (m *ContinuationManager) lockChild(childID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.childLocks[childID]
	if !ok {
		l = &sync.Mutex{}
		m.childLocks[childID] = l
	}
	return l
}

// StartContinuable starts one continuable background child (dsh
// startContinuable): reserve the durable identity, resolve the provider's
// detached creation spec, create the child Agent, and submit the initial
// prompt. Resolves when inbox acceptance yields the message id — without
// waiting for the turn to start. Every failure before that acceptance
// rejects without either id, rolling the child back entirely.
func (m *ContinuationManager) StartContinuable(spec *ContinuableStartSpec) (ContinuableStart, error) {
	req := spec.Request
	parent := req.Parent
	if err := m.assertAdmitting(parent); err != nil {
		return ContinuableStart{}, err
	}
	if _, err := m.requirePersistence(); err != nil {
		return ContinuableStart{}, err
	}
	if err := AssertMaxDepth(req.MaxDepth); err != nil {
		return ContinuableStart{}, err
	}
	childID := newUUID()
	childDepth, err := ResolveChildDepth(parent, req.MaxDepth)
	if err != nil {
		return ContinuableStart{}, err
	}
	// 快照先于任何 await：非法 descriptor JSON 在子存在前拒绝。
	agentProvider := parent.Options().Provider
	agentModel := parent.Options().Model
	if req.AgentOptions != nil {
		if req.AgentOptions.Provider != "" {
			agentProvider = req.AgentOptions.Provider
		}
		if req.AgentOptions.Model != "" {
			agentModel = req.AgentOptions.Model
		}
	}
	descriptor, err := SnapshotDescriptor(DescriptorData{
		Version:       SubagentDescriptorVersion,
		Mode:          DescriptorModeContinuable,
		Provider:      spec.Provider,
		Label:         spec.Label,
		AgentProvider: agentProvider,
		AgentModel:    agentModel,
		Persona:       req.Persona,
		ToolFilter:    req.ToolFilter,
	})
	if err != nil {
		return ContinuableStart{}, err
	}
	// 捕获先于第一个 await：父稍后的切换属于父的未来。
	delegated := CaptureDelegatedPolicyOverrides(m.ctx, parent)

	prepared, err := m.host.prepareContinuable(spec.Provider, &ContinuableCreateRequest{
		SessionID: childID,
		Parent:    parent,
		Signal:    spec.Signal,
	})
	if err != nil {
		return ContinuableStart{}, err
	}
	if err := aborted(spec.Signal); err != nil {
		return ContinuableStart{}, err
	}
	if err := m.assertAdmitting(parent); err != nil {
		return ContinuableStart{}, err
	}

	lineageSeedLength := len(prepared.Seed)
	seed := SeedDescriptorTurn(childID, prepared.Seed, descriptor)

	lock := m.lockChild(childID)
	lock.Lock()
	defer lock.Unlock()
	act, err := m.materialize(materializeInputs{
		childID:     childID,
		provider:    spec.Provider,
		parent:      parent,
		create:      &createInputs{seed: seed, delegated: delegated, childDepth: childDepth, lineageSeedLength: lineageSeedLength},
		agentOpts:   ResolveChildAgentOptions(parent, req.AgentOptions, childDepth),
		composition: ChildComposition{Persona: req.Persona, ToolFilter: req.ToolFilter},
		signal:      spec.Signal,
	})
	if err != nil {
		return ContinuableStart{}, err
	}
	prompt := req.Prompt
	if seesAdjacentSendMessage(act.agent) {
		// The child can answer through send_message: tell it to (dsh
		// withContinuableReturnGuidance).
		prompt = withContinuableReturnGuidance(parent.ID(), prompt)
	}
	messageID, err := m.submitMaterialized(act, prompt, SubagentFollowupOptions{Source: llm.Source{Kind: llm.SourceUser}, Signal: spec.Signal}, parent)
	if err != nil {
		return ContinuableStart{}, err
	}
	// dsh submitMaterialized publish step: the accepted child enters its
	// parent's catalog (the browser's child tree reads it).
	EstablishCatalogChild(parent.Session(), act.agent.Session().Header(), DescriptorModeContinuable, spec.Label)
	return ContinuableStart{ChildID: childID, MessageID: messageID}, nil
}

// Followup delivers one later message to a known continuable child as its
// next FIFO turn (dsh followup). Routing depends only on Activation
// residency: a resident Activation submits, an absent one cold-resumes.
func (m *ContinuationManager) Followup(parent agent.Agent, childID string, content []llm.ContentBlock, options SubagentFollowupOptions) (string, error) {
	if err := m.assertAdmitting(parent); err != nil {
		return "", err
	}
	for {
		lock := m.lockChild(childID)
		lock.Lock()
		m.mu.Lock()
		act := m.activations[childID]
		m.mu.Unlock()
		var (
			messageID string
			err       error
			wait      chan struct{}
		)
		if act == nil {
			messageID, err = m.coldResume(parent, childID, content, options)
		} else if act.closing() != nil {
			// 处置已经开始：等释放后冷续（dsh 送递-处置赛跑的
			// coldResume 重试）。
			wait = act.closing()
		} else {
			messageID, err = m.submitAdmitted(act, content, options, parent)
		}
		lock.Unlock()
		if wait == nil {
			return messageID, err
		}
		<-wait
		if err := m.assertAdmitting(parent); err != nil {
			return "", err
		}
		if err := aborted(options.Signal); err != nil {
			return "", err
		}
	}
}

// Interrupt interrupts one live continuable child's current turn (dsh
// interrupt). Admission is synchronous and the effect is asynchronous.
// An absent target is an accepted no-op.
func (m *ContinuationManager) Interrupt(targetSessionID string, authority SubagentInterruptAuthority) error {
	if authority.Kind == "ancestor" {
		caller := authority.Agent
		registry := m.agents()
		live, _ := registry.Get(caller.ID())
		if live != caller {
			return newSubagentError(ErrUnauthorized,
				fmt.Sprintf("interrupting %q requires the exact live ancestor agent", targetSessionID))
		}
		if caller.ID() == targetSessionID {
			return newSubagentError(ErrUnauthorized,
				fmt.Sprintf("agent %q cannot interrupt itself", caller.ID()))
		}
	}
	m.mu.Lock()
	act := m.activations[targetSessionID]
	m.mu.Unlock()
	if act == nil {
		return nil
	}
	if authority.Kind == "user" {
		if act.agent.Session().Header().ParentSession != authority.ParentSessionID {
			return newSubagentError(ErrUnauthorized,
				fmt.Sprintf("subagent %q belongs to another parent session", targetSessionID))
		}
	} else if stored, ok := act.ancestry[authority.Agent.ID()]; !ok || stored != authority.Agent {
		return newSubagentError(ErrUnauthorized,
			fmt.Sprintf("subagent %q is not a live descendant of agent %q", targetSessionID, authority.Agent.ID()))
	}
	if act.closing() != nil {
		return nil
	}
	// keepInbox: true 的 Go 等价——只取消运行中回合，队列保留。
	_ = act.agent.CancelKeepInbox()
	return nil
}

// SendMessage delivers one model-authored message to a direct continuable
// child or to the sender's direct parent (dsh sendMessage). Both
// directions steer: a working recipient receives it at its next step, an
// idle one starts a turn with it. A missing direct child cold-resumes.
// Returns the accepted message id.
func (m *ContinuationManager) SendMessage(sender agent.Agent, targetID string, content []llm.ContentBlock, signal context.Context) (string, error) {
	if live, ok := m.agents().Get(sender.ID()); !ok || live != sender {
		return "", newSubagentError(ErrUnauthorized, "message delivery requires the exact live sender agent")
	}
	if err := m.assertAdmitting(sender); err != nil {
		return "", err
	}
	m.mu.Lock()
	senderAct := m.activations[sender.ID()]
	m.mu.Unlock()
	if senderAct != nil && senderAct.agent == sender && senderAct.parentSession == targetID {
		if err := aborted(signal); err != nil {
			return "", err
		}
		return m.sendToParent(senderAct, sender, content)
	}
	if sender.Session().Header().ParentSession == targetID {
		return "", newSubagentError(ErrUnauthorized, fmt.Sprintf(
			"agent %q is not a resident continuable child and cannot send to parent %q", sender.ID(), targetID))
	}
	return m.Followup(sender, targetID, content, SubagentFollowupOptions{
		Source:   agentMessageSource(sender),
		Signal:   signal,
		Delivery: "steer",
		lead:     sender,
	})
}

// sendToParent delivers one resident continuable child's message to its
// live direct parent (dsh sendToParent + sendWaking 'steer').
func (m *ContinuationManager) sendToParent(act *activation, sender agent.Agent, content []llm.ContentBlock) (string, error) {
	if act.closing() != nil {
		return "", newSubagentError(ErrActivationClosing,
			fmt.Sprintf("subagent %q activation is being disposed; the message was not delivered", sender.ID()))
	}
	parent, ok := m.agents().Get(act.parentSession)
	if !ok {
		return "", newSubagentError(ErrParentUnavailable, "direct parent is not live; the message was not delivered")
	}
	message := createAgentMessage(sender, content)
	if err := m.sendWaking(parent, message); err != nil {
		return "", newSubagentError(ErrParentUnavailable, "direct parent is not live; the message was not delivered")
	}
	return message.ID, nil
}

// sendWaking steers message into parent and, when the parent is itself a
// resident continuable child, wakes its settlement watcher so it
// re-observes quiescence (dsh sendWaking).
func (m *ContinuationManager) sendWaking(parent agent.Agent, message llm.Message) error {
	var err error
	if fa, ok := parent.(agent.FollowupAgent); ok {
		err = fa.Steer(message)
	} else {
		err = parent.Send(message)
	}
	m.mu.Lock()
	parentAct := m.activations[parent.ID()]
	m.mu.Unlock()
	if parentAct != nil && parentAct.agent == parent {
		parentAct.wake()
	}
	return err
}

// Drain closes admission and disposes the stable live Activation forest
// child-first (dsh drain).
func (m *ContinuationManager) Drain() error {
	m.mu.Lock()
	m.draining = true
	owned := map[string]bool{}
	for _, act := range m.activations {
		for childID := range act.ownedChildren {
			owned[childID] = true
		}
	}
	var roots []*activation
	for id, act := range m.activations {
		if !owned[id] {
			roots = append(roots, act)
		}
	}
	m.mu.Unlock()
	return m.disposeRoots(roots)
}

// DrainDescendants stops only the continuable descendants of exact live
// host-owned parents (dsh drainDescendants).
func (m *ContinuationManager) DrainDescendants(parents []agent.Agent) error {
	registry := m.agents()
	roots := []agent.Agent{}
	for _, p := range parents {
		if live, _ := registry.Get(p.ID()); live == p {
			roots = append(roots, p)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	m.mu.Lock()
	for _, root := range roots {
		m.closingMembersLocked(root.ID())[root.ID()] = root
	}
	var targets []*activation
	for _, act := range m.activations {
		owners := []agent.Agent{}
		for _, root := range roots {
			if act.agent != root {
				if stored, ok := act.ancestry[root.ID()]; ok && stored == root {
					owners = append(owners, root)
				}
			}
		}
		if len(owners) == 0 {
			continue
		}
		targets = append(targets, act)
		for _, owner := range owners {
			members := m.closingMembersLocked(owner.ID())
			members[act.agent.ID()] = act.agent
			for id, a := range m.liveLineage(act.agent) {
				members[id] = a
			}
		}
	}
	ownedTargets := map[string]bool{}
	for _, act := range targets {
		for childID := range act.ownedChildren {
			ownedTargets[childID] = true
		}
	}
	var targetRoots []*activation
	for _, act := range targets {
		if !ownedTargets[act.childID] {
			targetRoots = append(targetRoots, act)
		}
	}
	m.mu.Unlock()

	// 同步跨度内打开全部事务：取消自顶向下传播（dsh dispose 同款）。
	for _, act := range targets {
		m.dispose(act)
	}
	return m.disposeRoots(targetRoots)
}

// disposeRoots disposes independent roots and reports every branch failure
// after all settle (dsh disposeRoots).
func (m *ContinuationManager) disposeRoots(roots []*activation) error {
	errs := []string{}
	for _, act := range roots {
		m.dispose(act)
		if err := m.waitDisposal(act); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return newSubagentError(ErrActivationTeardownFailed,
			fmt.Sprintf("continuable subagent teardown failed for %d activation(s): %s", len(errs), strings.Join(errs, "; ")))
	}
	return nil
}

// materializeInputs is the shared fresh/resumed materialization input
// (dsh MaterializeInputs).
type materializeInputs struct {
	childID  string
	provider string
	parent   agent.Agent
	// create is present for a fresh child; nil for a cold resume, which
	// loads the persisted session (including the delegation policy events
	// a fresh creation seeded).
	create      *createInputs
	agentOpts   agent.CreateAgentOptions
	composition ChildComposition
	signal      context.Context
}

type createInputs struct {
	seed              []session.Event
	delegated         DelegatedPolicyOverrides
	childDepth        int
	lineageSeedLength int
}

// poolFor returns the capacity pool a child of parent draws from: a
// resident continuable parent shares its own pool; any other parent is a
// root with its own (dsh resident.get(parent)?.pool ?? rootPool(parent)).
func (m *ContinuationManager) poolFor(parent agent.Agent) *activationPool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if act := m.activations[parent.ID()]; act != nil && act.pool != nil {
		return act.pool
	}
	pool := m.rootPools[parent.ID()]
	if pool == nil {
		pool = &activationPool{}
		m.rootPools[parent.ID()] = pool
	}
	return pool
}

// materialize creates or resumes the child Agent, installs the handle in
// a fresh Activation, and registers ownership on a continuation-managed
// parent. Rejection leaves no Activation, no handle, and no ownership
// membership. The caller holds the per-child lock.
func (m *ContinuationManager) materialize(in materializeInputs) (*activation, error) {
	if err := m.assertAdmitting(in.parent); err != nil {
		return nil, err
	}
	if err := aborted(in.signal); err != nil {
		return nil, err
	}
	registry := m.agents()
	lineage := m.liveLineage(in.parent)
	// Reserve a slot in the pool shared through uninterrupted continuable
	// parent links before reconstruction (dsh materialize).
	pool := m.poolFor(in.parent)
	releaseSlot, err := pool.reserve(m.maxActive())
	if err != nil {
		return nil, err
	}

	setup := func(childCtx *cordis.Context, a agent.Agent) (func() error, error) {
		if in.create != nil {
			// 仅新鲜创建播种委派策略（任何 fork 前缀之后：fresh policy
			// wins stale seed state）；冷续重放已持久化的事件。
			AppendDelegatedPolicyOverrides(a.Session(), in.create.delegated)
		}
		overlays, err := BuildChildComposition(childCtx, in.composition)
		if err != nil {
			return nil, err
		}
		fa, ok := a.(agent.FollowupAgent)
		if !ok {
			return nil, fmt.Errorf("subagent: continuable child agent does not support scoped composition")
		}
		if err := fa.SetOverlays(overlays); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var child agent.Agent
	if in.create != nil {
		opts := in.agentOpts
		opts.ID = in.childID
		opts.ParentSession = in.parent.ID()
		opts.Origin = "subagent"
		opts.Seed = in.create.seed
		// 创建 seed = fork 前缀 + descriptor；header.seedLength 只记
		// 前缀（descriptor 是子自有事件）。
		opts.SeedLineage = in.create.lineageSeedLength
		opts.DelegationDepth = in.create.childDepth
		opts.SubagentDepth = in.create.childDepth
		opts.Signal = in.signal
		opts.Setup = setup
		child, err = registry.CreateWith(m.ctx, opts)
	} else {
		child, err = registry.ResumeWith(m.ctx, in.childID, agent.ResumeOptions{
			Provider: in.agentOpts.Provider,
			Model:    in.agentOpts.Model,
			Setup:    setup,
			Signal:   in.signal,
		})
	}
	if err != nil {
		releaseSlot()
		return nil, err
	}

	act := &activation{
		childID:       in.childID,
		parentSession: in.parent.ID(),
		provider:      in.provider,
		agent:         child,
		ancestry:      map[string]agent.Agent{child.ID(): child},
		ownedChildren: map[string]bool{},
		observer:      m.host.observeActivation(in.provider, in.childID, in.parent),
		wakeCh:        make(chan struct{}),
		pool:          pool,
		releaseSlot:   releaseSlot,
	}
	for _, a := range lineage {
		act.ancestry[a.ID()] = a
	}

	// 转移后：任何失败都要处置已建 handle、移除 Activation、回滚所有权。
	m.mu.Lock()
	m.activations[in.childID] = act
	m.mu.Unlock()
	if err := m.admitMaterialized(act, in.parent, in.signal); err != nil {
		m.rollbackUnpublished(act)
		return nil, err
	}
	m.watchSettlement(act)
	return act, nil
}

// admitMaterialized crosses the post-transfer admission cutoff: signal,
// drain, ownership, and the start edge publication.
func (m *ContinuationManager) admitMaterialized(act *activation, parent agent.Agent, signal context.Context) error {
	if err := aborted(signal); err != nil {
		return err
	}
	if err := m.assertAdmitting(parent); err != nil {
		return err
	}
	if err := m.acquireOwnership(parent, act.childID); err != nil {
		return err
	}
	// 发布 start 边（任何回合可跑之前）。
	act.observer.start(act.agent)
	return nil
}

// rollbackUnpublished releases an Activation whose start edge was not
// published (dsh rollbackUnpublished). Disposal failures cannot mask the
// admission failure.
func (m *ContinuationManager) rollbackUnpublished(act *activation) {
	m.dispose(act)
	go func() { <-act.closing() }()
}

// acquireOwnership registers the child in a continuation-managed parent's
// owned set before the child can run (dsh acquireOwnership).
func (m *ContinuationManager) acquireOwnership(parent agent.Agent, childID string) error {
	m.mu.Lock()
	parentAct := m.activations[parent.ID()]
	m.mu.Unlock()
	if parentAct == nil {
		return nil
	}
	if parentAct.closing() != nil {
		return newSubagentError(ErrActivationClosing,
			fmt.Sprintf("subagent parent %q is being disposed; the child was not established", parent.ID()))
	}
	parentAct.ownedChildren[childID] = true
	return nil
}

// isOwnedBy reports whether one live Activation is owned by another live
// Activation (dsh AgentRegistry.isOwnedBy — the API proxy's ownership
// fence for generic session entry points).
func (m *ContinuationManager) isOwnedBy(agentID, ownerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.activations[ownerID]
	return owner != nil && owner.ownedChildren[agentID]
}

// releaseOwnership removes one child from its live owner's set and lets
// that owner re-check settlement (dsh releaseOwnership).
func (m *ContinuationManager) releaseOwnership(childID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, candidate := range m.activations {
		if candidate.ownedChildren[childID] {
			delete(candidate.ownedChildren, childID)
			candidate.wake()
		}
	}
}

// submitMaterialized submits to a freshly materialized Activation or rolls
// it back completely (dsh submitMaterialized).
func (m *ContinuationManager) submitMaterialized(act *activation, content []llm.ContentBlock, options SubagentFollowupOptions, parent agent.Agent) (string, error) {
	messageID, err := m.submitAdmitted(act, content, options, parent)
	if err != nil {
		// 回滚处置失败不得掩盖准入失败。
		m.rollbackUnpublished(act)
		return "", err
	}
	return messageID, nil
}

// submitAdmitted crosses the final admission cutoff and submits without
// yielding (dsh submitAdmitted). The caller holds the per-child lock.
func (m *ContinuationManager) submitAdmitted(act *activation, content []llm.ContentBlock, options SubagentFollowupOptions, parent agent.Agent) (string, error) {
	if err := aborted(options.Signal); err != nil {
		return "", err
	}
	if err := m.assertAdmitting(parent); err != nil {
		return "", err
	}
	if act.closing() != nil {
		return "", newSubagentError(ErrActivationClosing,
			fmt.Sprintf("subagent %q activation is being disposed; the message was not accepted", act.childID))
	}
	if err := m.authorizeLineage(parent, act.childID, act.agent.Session().Header().ParentSession); err != nil {
		return "", err
	}
	if options.lead != nil {
		content = createAgentMessage(options.lead, content).Content
	}
	return m.submitWith(act, content, options.Source, parent, options.Delivery)
}

// submitWith is submit with an explicit delivery: "steer" joins the
// child's running turn at its nearest step (dsh deliverSubagentPrompt
// steer; an idle child falls back to a new turn), anything else queues.
func (m *ContinuationManager) submitWith(act *activation, content []llm.ContentBlock, source llm.Source, parent agent.Agent, delivery string) (string, error) {
	// 父发起的递送经所有权保持父存活：消息入子 inbox 前先建立。
	if err := m.acquireOwnership(parent, act.childID); err != nil {
		return "", err
	}
	message := llm.NewMessage(llm.RoleUser, content, source)
	send := act.agent.Send
	if steerer, ok := act.agent.(interface{ Steer(llm.Message) error }); ok && delivery == "steer" {
		send = steerer.Steer
	}
	if err := send(message); err != nil {
		return "", err
	}
	// 越过此点调用方拥有该子的 id：其最终结算必须向父交代。
	act.announced = true
	act.wake()
	return message.ID, nil
}

// coldResume cold-resumes a persisted child (dsh coldResume). The caller
// holds the per-child lock.
func (m *ContinuationManager) coldResume(parent agent.Agent, childID string, content []llm.ContentBlock, options SubagentFollowupOptions) (string, error) {
	pst, err := m.requirePersistence()
	if err != nil {
		return "", err
	}
	loaded, err := pst.LoadCached(childID)
	if err != nil {
		if err := aborted(options.Signal); err != nil {
			return "", err
		}
		return "", newSubagentError(ErrNotResumable, fmt.Sprintf("subagent %q is unavailable", childID))
	}
	if err := aborted(options.Signal); err != nil {
		return "", err
	}
	if err := m.assertAdmitting(parent); err != nil {
		return "", err
	}
	// 折 descriptor 前先授权持久化 header：只有子确切的 live 直接父
	// 能续它。
	if err := m.authorizeLineage(parent, childID, loaded.Header().ParentSession); err != nil {
		return "", err
	}
	// 只折子自有后缀：fork 前缀回放父日志，父自身是续传子时可能带
	// ANCESTOR 的 descriptor。
	descriptor, ok, err := FoldDescriptor(loaded.Events(), loaded.Header().SeedLength)
	if err != nil || !ok || descriptor.Mode != DescriptorModeContinuable {
		return "", newSubagentError(ErrNotResumable,
			fmt.Sprintf("subagent %q has no supported continuation state and cannot be resumed; do not retry send_message with this id", childID))
	}
	act, err := m.materialize(materializeInputs{
		childID:     childID,
		provider:    descriptor.Provider,
		parent:      parent,
		agentOpts:   agent.CreateAgentOptions{Provider: descriptor.AgentProvider, Model: descriptor.AgentModel},
		composition: ChildComposition{Persona: descriptor.Persona, ToolFilter: descriptor.ToolFilter},
		signal:      options.Signal,
	})
	if err != nil {
		if err := aborted(options.Signal); err != nil {
			return "", err
		}
		var se *SubagentError
		if errors.As(err, &se) {
			return "", se
		}
		return "", newSubagentError(ErrNotResumable, fmt.Sprintf("subagent %q is unavailable", childID))
	}
	return m.submitMaterialized(act, content, options, parent)
}

// authorizeLineage authorizes one operation against the durable
// direct-parent lineage (dsh authorizeLineage).
func (m *ContinuationManager) authorizeLineage(parent agent.Agent, childID, parentSession string) error {
	registry := m.agents()
	live, _ := registry.Get(parent.ID())
	if live != parent {
		return newSubagentError(ErrUnauthorized,
			fmt.Sprintf("subagent %q delivery requires the exact live parent agent", childID))
	}
	if parentSession != parent.ID() {
		return newSubagentError(ErrUnauthorized, fmt.Sprintf("subagent %q belongs to another parent session", childID))
	}
	return nil
}

// stateOf derives residency from Agent quiescence and the owned-child set
// (dsh stateOf). The Go Send is synchronous, so no accepted-window set is
// needed.
func (m *ContinuationManager) stateOf(act *activation) string {
	if act.agent.Status() == "running" {
		return "running"
	}
	if len(act.ownedChildren) > 0 {
		return "waiting"
	}
	return "settled"
}

// watchSettlement follows one Activation to settlement (dsh
// watchSettlement): wait for Agent quiescence, then for every owned child
// to complete disposal, and dispose the handle once both hold.
func (m *ContinuationManager) watchSettlement(act *activation) {
	go func() {
		for {
			if act.closing() != nil {
				return
			}
			// 始终双选：一个在 watcher 首采样前就已结束的回合，其 idle
			// 通道已闭——漏看它会让 Activation 永不结算。
			select {
			case <-act.agent.WhenIdle():
			case <-act.wakeC():
			}
			if act.closing() != nil {
				return
			}
			// 结算判定在子锁内，与送递互斥：并发送递要么先准入、要么
			// 等释放后冷续（dsh 锁内判定 + 锁外等待）。
			lock := m.lockChild(act.childID)
			lock.Lock()
			if act.closing() != nil || m.stateOf(act) != "settled" {
				lock.Unlock()
				// 未结算：闲 agent 的 idle 已闭，重选会忙循环——只等
				// 下一次唤醒（新送递/所有权释放/处置都会 wake）。
				if act.agent.Status() != "running" {
					<-act.wakeC()
				}
				continue
			}
			// dispose 同步置位事务：准入在本临界区释放前关闭。
			m.dispose(act)
			lock.Unlock()
			if err := m.waitDisposal(act); err != nil {
				m.ctx.Logger().Warn(fmt.Sprintf("subagent %q activation teardown failed: %v", act.childID, err))
			}
			return
		}
	}()
}

// dispose opens (once) the disposal transaction and runs it (dsh dispose).
// The memoized channel is installed and the top-down cancel fires in one
// synchronous span before any wait; admission and reentrant teardown
// converge on the same owner.
func (m *ContinuationManager) dispose(act *activation) {
	done, opened := act.beginDisposal()
	if !opened {
		return
	}
	// 同步跨度：先唤醒 watcher、再取消自身（dsh finishDisposal 首个
	// 同步段——子代的取消不得先于祖先）。
	act.wake()
	_ = act.agent.Cancel()
	go func() {
		act.disposalErr = m.finishDisposal(act)
		close(done)
	}()
}

// waitDisposal awaits one disposal transaction and returns its error.
func (m *ContinuationManager) waitDisposal(act *activation) error {
	<-act.closing()
	return act.disposalErr
}

// finishDisposal propagates stop synchronously, then finishes the
// child-first release (dsh finishDisposal).
func (m *ContinuationManager) finishDisposal(act *activation) error {
	childID := act.childID
	// 循环等待：一个在处置窗口内 re-arm 的回合会更换 idle 通道——
	// 旧通道关闭只表示回合边界被越过，必须重观测直到真正空闲。
	for act.agent.Status() == "running" {
		<-act.agent.WhenIdle()
	}
	// 子先释放：取消已传播，但每个自有子完成处置后才移除本 handle。
	var children []*activation
	for id := range act.ownedChildren {
		m.mu.Lock()
		c := m.activations[id]
		m.mu.Unlock()
		if c != nil {
			children = append(children, c)
		}
	}
	errs := []string{}
	for _, child := range children {
		m.dispose(child)
		if err := m.waitDisposal(child); err != nil {
			errs = append(errs, err.Error())
		}
	}
	var failure error
	if len(errs) > 0 {
		failure = newSubagentError(ErrActivationTeardownFailed,
			fmt.Sprintf("subagent %q child teardown failed: %s", childID, strings.Join(errs, "; ")))
	}

	// 静默后尽力 flush（失败只记录，不阻断释放）。
	if m.persistence != nil {
		if err := m.persistence.Checkpoint(childID); err != nil {
			m.ctx.Logger().Warn(fmt.Sprintf("subagent %q best-effort final session flush failed: %v", childID, err))
		}
	}

	// 子还活着时捕获终止事实（handle 处置会注销它）。
	act.observer.capture(act.agent)

	if err := m.agents().Dispose(childID); err != nil {
		failure = joinTeardown(failure, newSubagentError(ErrActivationTeardownFailed,
			fmt.Sprintf("subagent %q activation handle disposal failed: %v", childID, err)))
	}

	// 只有此刻 Activation 才消失：处置落定前保留条目，赛跑的递送等
	// 释放而非冷续进仍注册的 agent。
	m.mu.Lock()
	delete(m.activations, childID)
	m.mu.Unlock()
	// The handle is gone: return this epoch's slot.
	if act.releaseSlot != nil {
		act.releaseSlot()
	}
	// 释放所有权之前投递结算交代（父还在数这个子，不能被判 settled）。
	m.notifySettlement(act, act.observer.terminal(failure))
	// 失败也释放所有权：保留失败的子会永远钉住祖先。
	m.releaseOwnership(childID)
	// 处置结果已知后才发 end 边。
	act.observer.settle(failure)
	return failure
}

func joinTeardown(existing, next error) error {
	if existing == nil {
		return next
	}
	return newSubagentError(ErrActivationTeardownFailed,
		fmt.Sprintf("subagent teardown failed at multiple boundaries: %v; %v", existing, next))
}

// notifySettlement tells the durable direct parent that this child produced
// everything it is going to (dsh notifySettlement). Never blocks disposal:
// a delivery failure is logged and dropped.
func (m *ContinuationManager) notifySettlement(act *activation, terminal activationTerminal) {
	if !act.announced {
		return
	}
	parent, ok := m.agents().Get(act.parentSession)
	if !ok {
		return
	}
	content := []llm.ContentBlock{llm.NewTextBlock(settlementSummary(act.childID, terminal.stopReason))}
	// Only nonempty text blocks: the parent receives this as a user
	// message and providers may reject nontext assistant blocks there.
	var closing []llm.ContentBlock
	for _, b := range terminal.output {
		if b.Type == llm.BlockText && b.Text != "" {
			closing = append(closing, b)
		}
	}
	if len(closing) == 0 {
		content = append(content, llm.NewTextBlock("It left no closing message."))
	} else {
		content = append(content, llm.NewTextBlock("Its closing message:"))
		content = append(content, closing...)
	}
	message := llm.NewMessage(
		llm.RoleUser,
		content,
		llm.Source{
			Kind:            llm.SourceSubagentSettled,
			Form:            llm.SourceFormNotice,
			Summary:         settlementSummary(act.childID, terminal.stopReason),
			SenderSessionID: act.childID,
		},
	)
	// 父自身的 teardown 已开始：不得唤醒（inject 不产生回合）。
	if m.closingTeardownFor(parent) != "" {
		if fa, ok := parent.(agent.FollowupAgent); ok {
			_ = fa.Inject(message)
		}
		return
	}
	// 闲父无其它可看 → 一个普通回合；忙父被引导（steer）而非唤醒——
	// 多个子同时结算只花一步。
	if parent.Status() == "idle" {
		_ = parent.Send(message)
	} else if fa, ok := parent.(agent.FollowupAgent); ok {
		_ = fa.Steer(message)
	} else {
		_ = parent.Send(message)
	}
}

// settlementSummary is one line telling a parent that a background child is
// finished and why, in the parent's own task vocabulary (dsh
// settlementSummary, verbatim).
func settlementSummary(childID, stopReason string) string {
	subject := fmt.Sprintf("Background subagent %s", childID)
	switch stopReason {
	case StopReasonCompleted:
		return subject + " finished and will do no further work unless you send it more."
	case StopReasonAborted:
		return subject + " was stopped before it finished."
	case StopReasonMaxTokens:
		return subject + " ran out of room before it finished."
	case StopReasonRefusal:
		return subject + " declined the task."
	case StopReasonError:
		return subject + " failed before it finished."
	default:
		return fmt.Sprintf("%s ended abnormally (%s) before it finished.", subject, stopReason)
	}
}

// liveLineage returns the exact currently resolvable ancestry from agent
// upward (dsh liveLineage).
func (m *ContinuationManager) liveLineage(a agent.Agent) map[string]agent.Agent {
	lineage := map[string]agent.Agent{a.ID(): a}
	registry := m.agents()
	parentID := a.Session().Header().ParentSession
	for parentID != "" {
		parent, ok := registry.Get(parentID)
		if !ok || lineage[parent.ID()] != nil {
			break
		}
		lineage[parent.ID()] = parent
		parentID = parent.Session().Header().ParentSession
	}
	return lineage
}

// closingTeardownFor reports which teardown closed continuable admission
// for this agent's lineage (dsh closingTeardownFor): "manager" or a root
// id; "" while admission is open.
func (m *ContinuationManager) closingTeardownFor(a agent.Agent) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.draining {
		return "manager"
	}
	lineage := m.liveLineage(a)
	for rootID, members := range m.closingScopes {
		if members[a.ID()] != nil || lineage[rootID] != nil {
			return rootID
		}
	}
	return ""
}

// assertAdmitting rejects new admission once the manager or this exact
// parent tree began draining (dsh assertAdmitting).
func (m *ContinuationManager) assertAdmitting(a agent.Agent) error {
	closing := m.closingTeardownFor(a)
	if closing == "" {
		return nil
	}
	if closing == "manager" {
		return newSubagentError(ErrDraining, "continuable subagents are draining; the operation was not admitted")
	}
	return newSubagentError(ErrDraining,
		fmt.Sprintf("continuable subagents below parent %q are draining; the operation was not admitted", closing))
}

// closingMembersLocked returns the retained member set for one exact
// scoped-teardown root (dsh closingMembers). The caller holds m.mu.
func (m *ContinuationManager) closingMembersLocked(rootID string) map[string]agent.Agent {
	members, ok := m.closingScopes[rootID]
	if !ok {
		members = map[string]agent.Agent{}
		m.closingScopes[rootID] = members
	}
	return members
}

// agents resolves the Agent registry service (captured at construction).
func (m *ContinuationManager) agents() *agent.AgentRegistry {
	return m.registry
}

// requirePersistence resolves the persistence service continuable children
// require, or fails loud (dsh requirePersistence).
func (m *ContinuationManager) requirePersistence() (*persistence.Store, error) {
	if m.persistence == nil {
		return nil, newSubagentError(ErrPersistenceUnavailable,
			"continuable subagents require session persistence (load a dsh-session-persistence backend)")
	}
	return m.persistence, nil
}

// aborted re-throws a caller signal as the standard pre-acceptance abort.
func aborted(signal context.Context) error {
	if signal == nil {
		return nil
	}
	select {
	case <-signal.Done():
		return &SubagentError{Code: "ABORTED", Msg: "subagent operation aborted"}
	default:
		return nil
	}
}

// newUUID mints a random UUID v4 (dsh randomUUID()).
func newUUID() string { return crypto.RandomUUID() }
