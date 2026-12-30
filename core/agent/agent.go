// Package agent is the Go port of @deepseek-ai/dsh-agent: the AgentRegistry
// (ctx service "agents"), the Agent interface, and the agent-scoped event
// vocabulary.
//
// Scope adaptation (§3.3 of docs/migration.md): each agent owns a forked
// context (owner.IsolateShared("agents", agentID)); agent events are
// dispatched with EmitScoped + ScopeFilter("agents"), so they reach exactly
// that agent's subtree. Global observers subscribe with
// ListenerOptions{Global: true}.
package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// ErrMaintenanceBusy is the synchronous throw from Agent.RunMaintenance
// when the agent already owns work (a turn is running OR another
// maintenance task is in progress). dsh
// `packages/core/agent/src/runtime-types.ts:192-202` — `runMaintenance`
// throws `agent "..." already has active work` when `phase.kind !==
// 'idle'`. The schedule runtime uses this to defer via `whenIdle()` and
// retry on the next trigger; the goal-round-driver does not need it.
var ErrMaintenanceBusy = errors.New("agent: maintenance phase busy")

// ErrStepBlocked is returned by an agent/pre-step listener that rejects
// the proposed step outright (dsh preStep decision {kind: 'reject'}): the
// loop ends the turn as {kind: "blocked"} without a model request and
// drops the claimed messages instead of restoring them, so a gated
// session does not spin on its own inbox. The archived-session gate uses
// it.
var ErrStepBlocked = errors.New("agent: step blocked")

// MessagePreparerService is the ctx service key of the optional
// MessagePreparer the loop consults after the pre-step fence.
const MessagePreparerService = "sessionReferenceResolver"

// MessagePreparer rewrites the messages a step just claimed before they are
// logged (dsh session-reference's prepended agent/pre-step listener). It runs
// in the loop outside the scheduler lock: preparation reads other sessions'
// logs and may persist spill artifacts, which a waterfall listener must not
// do. An error ends the turn and the claimed messages are not logged.
type MessagePreparer interface {
	PrepareMessages(ctx context.Context, a Agent, messages []llm.Message) ([]llm.Message, error)
}

// TurnStoppingHookService is the ctx service key of the optional
// TurnStoppingHook the loop consults when a turn is about to end.
const TurnStoppingHookService = "workspaceChanges"

// TurnStoppingHook observes a turn right after the agent/turn-stopping
// dispatch, before turn/end is logged (dsh workspace-changes' async
// agent/turn-stopping listener). It runs in the loop outside the scheduler
// lock, so it may run git and append events; it cannot keep the turn open.
type TurnStoppingHook interface {
	TurnStopping(ctx context.Context, sessionID string, turn int)
}

// AgentCreated fires when an agent is registered (dsh agent/created,
// scope-filtered dispatch).
var AgentCreated = cordis.NewEmitEvent[CreatedPayload]("agent/created")

// AgentDisposed fires when an agent is disposed (dsh agent/disposed,
// scope-filtered dispatch).
var AgentDisposed = cordis.NewEmitEvent[DisposedPayload]("agent/disposed")

// AgentError fires when a turn fails (dsh agent/error, scope-filtered).
var AgentError = cordis.NewEmitEvent[ErrorPayload]("agent/error")

// AgentSessionStart fires when an agent's session start sequence completes
// (dsh agent/session-start). Synchronous, veto-less notification — the
// factory's setup(agentCtx, agent) transaction owns the gates that must
// finish before publication. Fired from AgentRegistry.publish, alongside
// agent/created, so listeners observe the canonical sequence.
//
// dsh parity (Phase 3 v0.1.5-rc.2): the upstream constant moved here from
// the agent-loop package; the wire name is unchanged. Payload shape:
// { agent, source } where source is "create" / "resume" / "import".
var AgentSessionStart = cordis.NewEmitEvent[SessionStartPayload]("agent/session-start")

// SessionStartPayload is the agent/session-start payload.
type SessionStartPayload struct {
	Agent  Agent
	Source string
}

// AssistantStreamAttempt is the per-attempt assistant stream recorder.
// dsh emits `agent/assistant-stream` with each chunk frame as it lands;
// declaring this here keeps the vocabulary next to the other agent
// events even though the actual frame-fire lives in agent-loop (no
// package cycle — the loop imports the event by name).
//
// dsh parity (Phase 3 v0.1.5-rc.2): a new emit; older go-harness releases
// pre-aggregate the stream into a single content block on session/append,
// which left sub-agent UIs (the goal round driver's progress UI in
// particular) blind to partial progress. Wire shape: { frame: AssistantFrame }.
var AssistantStreamEvent = cordis.NewEmitEvent[AssistantStreamPayload]("agent/assistant-stream")

// AssistantStreamPayload is the agent/assistant-stream payload.
type AssistantStreamPayload struct {
	// SessionID is the session whose Agent produced the frame; the host
	// routes frames to that session's followers only.
	SessionID string
	Frame     AssistantStreamFrame
}

// RequestErrorEvent is the waterfall fired when an LLM attempt finishes
// with `kind: 'error'` or `kind: 'aborted'` (dsh agent/request-error).
// Listeners return a RequestErrorAction; the loop honors `retry` and
// re-dispatches the prepared call, otherwise it raises the LlmError.
// Declared here to avoid the agent-loop → agent cycle.
//
// dsh parity (Phase 3 v0.1.5-rc.2): added in this version. Wire shape:
// { turn, step, provider, failure, retryPolicy, signal }.
var RequestErrorEvent = cordis.NewWaterfallEvent[*RequestErrorPayload, *RequestErrorAction]("agent/request-error")

// RequestErrorPayload is the agent/request-error payload.
type RequestErrorPayload struct {
	// Agent is the agent whose attempt failed (dsh payload.agent).
	Agent       Agent
	Turn        int
	Step        int
	Provider    string
	Failure     any
	RetryPolicy any
	Signal      any
}

// RequestErrorAction is the listener return value. Nil or {kind:"continue"}
// means "raise the LlmError"; {kind:"retry", maxAttempts} means "retry the
// prepared call".
type RequestErrorAction struct {
	Kind        string
	MaxAttempts int
	// Repair, when set on a retry, is a durable surface repair the loop
	// runs after the waterfall returns and before re-deriving the request
	// (e.g. recording an image/offload decision). Waterfall listeners run
	// under the scheduler lock and must not append session events
	// themselves (a synchronous session emit would deadlock); dsh listeners
	// append inline. A repair that reports false makes no progress and the
	// failure is raised instead of retrying.
	Repair func() bool
}

// AgentStatus fires when an agent transitions between idle and running
// (dsh agent/status; the fused dispatcher injects {agent, status}). The
// payload is a plain (agentID, status) pair so global listeners don't
// dereference a possibly-disposed Agent.
var AgentStatus = cordis.NewEmitEvent[StatusPayload]("agent/status")

// StatusPayload is the agent/status payload. Status is "idle" or
// "running"; the dsh "maintenance" phase collapses to "idle" and the
// Go loop never enters maintenance.
type StatusPayload struct {
	AgentID string
	Status  string
}

// PreStepEvent is the agent/pre-step waterfall (dsh): listeners may rewrite
// the assembled prompt before the request is built. Declared here instead of
// in agent-loop to avoid a package cycle; the loop dispatches it.
var PreStepEvent = cordis.NewWaterfallEvent[*PreStepRequest, any]("agent/pre-step")

// RequestEvent is the agent/request waterfall (dsh): listeners may rewrite
// the fully built request before streaming.
var RequestEvent = cordis.NewWaterfallEvent[*RequestPayload, any]("agent/request")

// TurnStoppingEvent is the agent/turn-stopping serial event (dsh parity).
// The loop fires it at the end of a step whose model response produced no
// tool calls AND whose inbox is empty — the moment the loop would
// otherwise close the turn. dsh README §"No built-in turn budget" makes
// this the canonical extension point for runaway-turn policies; in
// go-harness, the DefaultMaxSteps hard cap (now LegacyMaxSteps opt-in)
// is replaced by listeners here.
//
// Listener semantics:
//   - Returns nil / returns a value / no-op → turn continues normally
//     (the loop checks the inbox again to honor any messages Steer
//     queued during the listener).
//   - Throws an error → the loop ends the turn with
//     {kind:"error", error:{code:"UNKNOWN", message:<err>}} (dsh
//     parity — agent.ts:311-332 maps every non-LlmError to UNKNOWN).
//
// Signal carries the per-turn context (dsh AbortSignal → Go
// context.Context) so listeners observe mid-listener cancel.
//
// Declared here instead of in agent-loop to avoid a package cycle; the
// loop dispatches it.
//
// Scope-filtered dispatch (dsh @deepseek-ai/dsh-scope): agent-scoped
// listeners receive only this agent. Global observers subscribe with
// ListenerOptions{Global: true}.
//
// @mode serial
var TurnStoppingEvent = cordis.NewSerialEvent[*TurnStoppingPayload, any]("agent/turn-stopping")

// TurnStoppingPayload is the agent/turn-stopping payload.
type TurnStoppingPayload struct {
	Agent  Agent
	Turn   int
	Signal context.Context
}

// AgentInboxInserted fires when a message is appended to an agent's inbox
// (Send/Steer/Followup). The payload is a single message; listeners can
// inspect Source / Content to decide whether to act (the goal-round-driver
// pauses its reservation when a non-goal prompt lands — dsh agent/inbox/
// inserted).
var AgentInboxInserted = cordis.NewEmitEvent[InboxInsertedPayload]("agent/inbox/inserted")

// AgentInboxClaimed fires when the loop drains the inbox at a turn start
// or at a steer boundary (the batched claim — several messages from one
// push share one event). The dsh equivalent is agent/inbox/claimed.
var AgentInboxClaimed = cordis.NewEmitEvent[InboxClaimedPayload]("agent/inbox/claimed")

// AgentInboxDiscarded fires when a claimed message is dropped without
// being processed (today: the parked-before-turn-start path where the
// agent was disposed mid-claim). The dsh equivalent is agent/inbox/
// discarded; future work wires this through the pre-step fence when a
// listener rejects a single claimed message.
var AgentInboxDiscarded = cordis.NewEmitEvent[InboxDiscardedPayload]("agent/inbox/discarded")

// AgentInboxRemoved fires when an external mutation drops a queued
// message from the inbox (dsh agent/inbox/removed, fired by
// session.updateQueue action {kind:'remove'}). Payload carries the
// removed message so listeners can audit the dropped content.
var AgentInboxRemoved = cordis.NewEmitEvent[InboxRemovedPayload]("agent/inbox/removed")

// AgentInboxEdited fires when an external mutation rewrites the content
// blocks of a queued message (dsh agent/inbox/edited, fired by
// session.updateQueue action {kind:'edit'}). Payload carries the
// post-edit message; the prior content is no longer observable here.
var AgentInboxEdited = cordis.NewEmitEvent[InboxEditedPayload]("agent/inbox/edited")

// InboxInsertedPayload is the agent/inbox/inserted payload.
type InboxInsertedPayload struct {
	AgentID string
	Message llm.Message
}

// InboxClaimedPayload is the agent/inbox/claimed payload. Messages is the
// batch just claimed from the inbox (turn-start batch or steered batch).
type InboxClaimedPayload struct {
	AgentID  string
	Messages []llm.Message
}

// InboxDiscardedPayload is the agent/inbox/discarded payload.
type InboxDiscardedPayload struct {
	AgentID string
	Message llm.Message
}

// InboxRemovedPayload is the agent/inbox/removed payload.
type InboxRemovedPayload struct {
	AgentID string
	Message llm.Message
}

// InboxEditedPayload is the agent/inbox/edited payload.
type InboxEditedPayload struct {
	AgentID string
	Message llm.Message
}

// CreatedPayload is the agent/created payload.
//
// dsh parity (Phase 4 v0.1.6-alpha.2): upstream added `source` + optional
// `signal` to the payload. `source` mirrors `agent/session-start`'s
// SessionStartSource (fresh create / resume / clear / compaction) so a
// single event now covers both lifecycle moments. `signal` lets a listener
// observe factory initialization cancellation when one is in flight.
//
// SessionID remains a go-harness-only extension; the front-end never reads
// it (sessions are addressed through `agent.session()` on the same scope),
// and downstream listeners can ignore it without breaking parity.
type CreatedPayload struct {
	Agent     Agent
	SessionID string
	Source    string          // dsh parity: "create" | "resume" | "clear" | "compaction"
	Signal    context.Context // dsh parity: factory init cancellation, when provided
}

// DisposedPayload is the agent/disposed payload.
type DisposedPayload struct {
	AgentID string
}

// AgentCancelCause mirrors dsh AgentCancelCause
// (packages/core/session/src/types.ts:138-145). Serialized as
// `turn/end {reason: {kind: "aborted", reason: <this>}}` so the dsh
// front-end can render the cancellation origin.
type AgentCancelCause struct {
	Kind   string // "user" | "parent" | "hook" | "disposed" | "legacy"
	Reason string // only for "hook"; diagnostic message from the caller
}

// ErrorPayload is the agent/error payload.
type ErrorPayload struct {
	AgentID string
	// Err is the human-readable message (failure.Message, falling back to
	// err.Error() when Failure is nil). Kept for backward compatibility with
	// pre-2026-09 listeners.
	Err string
	// Turn / Step are the live counter values at the moment the error
	// surfaced; they let listeners correlate the error with a specific
	// step in the agent-loop log.
	Turn int
	Step int
	// Failure is the structured LlmFailure when the error originated in
	// the LLM adapter; nil for non-LLM errors (pre-step / request
	// waterfall / prompt assembly / out-of-loop Go panics).
	Failure *llm.LlmFailure
}

// PreStepRequest is the agent/pre-step payload. The assembled prompt is
// mutable; Messages is the per-step claimed batch that drove this step
// (turn-start claim on step 1, steered batch on later steps, nil when no
// new messages were claimed). Signal carries the per-step cancellation
// context so listeners can observe user-aborted / parent-interrupted
// termination mid-listener.
//
// Reject is the per-listener fence (the goal-round-driver's race fence
// sets it). When the listener returns a non-nil error AND pre.Reject is
// non-empty, the loop drops the listed Messages and restores the rest
// to the front of the agent's inbox so the next turn picks them up —
// the listener's rejected message(s) stay in the session log (visible
// to the surface fold) and require the producer side (driver / tool)
// to write a follow-up state event (e.g. goal/block) so the model sees
// why the rejected message is moot. A nil/empty Reject falls back to the
// pre-α-2 behavior: every claimed message is restored to inbox.
type PreStepRequest struct {
	Agent    Agent
	Turn     int
	Step     int
	Prompt   string
	Messages []llm.Message
	Signal   context.Context
	Reject   []string
}

// RequestPayload is the agent/request payload (the request options are
// mutable).
type RequestPayload struct {
	Agent   Agent
	Turn    int
	Step    int
	Options *llm.GenerateOptions
}

// Agent is the live agent interface (dsh Agent, Phase 1 subset).
type Agent interface {
	ID() string
	// Ctx is the agent-scoped context; agent events dispatch through it.
	Ctx() *cordis.Context
	Session() *session.Session
	// Options returns the creation options (routed provider/model fallback
	// for consumers like compaction summarization).
	Options() CreateAgentOptions
	// Selection returns the per-agent ModelSelectionRef attached by the
	// factory's installModelSelection hook. Nil when the agent predates the
	// install or the factory's Install call failed; callers that need to
	// notify an in-flight agent of a session.selectModel write read this
	// getter and call ref.Set(...)
	Selection() *ModelSelectionRef
	// Status reports "idle" or "running".
	Status() string
	// Send queues a user message: it claims the inbox at the next turn
	// boundary (dsh Agent.send with target next-turn).
	Send(msg llm.Message) error
	// Followup queues a synthetic user message that the next turn claims
	// (dsh Agent.followup). Today this is a stable alias of Send — it
	// enqueues on a running agent and wakes a new turn on an idle one —
	// but the dedicated method lets the loop evolve the semantics
	// (e.g. driver batched reservations) without touching every caller.
	// The goal-round-driver uses this to enqueue continuation rounds
	// carrying Source{Kind:"goal", Metadata:{goalId,revision,round}}.
	Followup(msg llm.Message) error
	// RunMaintenance claims the idle phase exclusively for a synthetic
	// task (dsh Agent.runMaintenance, packages/core/agent-loop/src/
	// agent.ts:157-177). Status stays "idle" publicly visible;
	// WhenIdle() follows the task plus any latched wake replay.
	// Synchronously returns ErrMaintenanceBusy when phase ≠ idle
	// (a turn is running OR another maintenance task holds the claim).
	//
	// fn receives a context that is canceled when the maintenance phase
	// ends — either fn returns, Cancel() wins the race, or the agent
	// is disposed. fn's (bool, error) return propagates to the caller:
	// false means "no useful work" and the runtime treats it like a
	// no-op (dsh driveOnce maints the same contract).
	//
	// Used by the schedule runtime (session-local reminders) to atomically
	// re-fold + re-decide + Followup + Append dispatch without competing
	// with a normal user turn.
	RunMaintenance(fn func(ctx context.Context) (bool, error)) (bool, error)
	// Cancel aborts the running turn; a cancel that arrives before any
	// turn opened parks the next one (dsh Agent.cancel with
	// keepInbox: false — disposal semantics). The default cause is
	// {Kind: "user"}; use CancelWithCause for other origins.
	Cancel() error
	// CancelWithCause is Cancel with an explicit AgentCancelCause (dsh
	// Agent.cancel with a typed reason). The cause is captured onto the
	// agent and recorded in the next `turn/end {reason: {kind: "aborted",
	// reason: <cause>}}` event.
	CancelWithCause(cause AgentCancelCause) error
	// CancelKeepInbox aborts only the running turn and preserves parked
	// inbox work (dsh Agent.cancel with keepInbox: true — the interrupt
	// path). An idle agent is an accepted no-op. The default cause is
	// {Kind: "user"}; use CancelKeepInboxWithCause for other origins.
	CancelKeepInbox() error
	// CancelKeepInboxWithCause is CancelKeepInbox with an explicit
	// AgentCancelCause; for example {Kind: "parent"} when a parent
	// agent interrupts a subagent.
	CancelKeepInboxWithCause(cause AgentCancelCause) error
	// WhenIdle returns a channel closed when the current turn finishes.
	WhenIdle() <-chan struct{}
	// RemoveInboxItem drops one queued message by id (dsh
	// session.updateQueue action {kind:'remove'}). Returns true when a
	// matching message was found and removed. The agent fires
	// agent/inbox/removed for any listener that wants to audit the drop
	// (the FE uses it to retire its local echo of a removed prompt).
	RemoveInboxItem(id string) bool
	// EditInboxItem rewrites the content blocks of one queued message
	// by id (dsh session.updateQueue action {kind:'edit'}). Returns
	// true when a matching message was found and edited. The agent
	// fires agent/inbox/edited; the prior content is not surfaced on
	// the event (callers that need it must snapshot before the call).
	EditInboxItem(id string, content []llm.ContentBlock) bool
}

// SetupFunc composes one child agent inside its unpublished creation window
// (dsh CreateAgentOptions.setup): it receives the agent-scoped context and
// the just-built (not yet published) agent, and returns the disposer for
// exactly that installation, run at agent disposal. An error rolls the
// creation back entirely — no publication, no agent/created event.
type SetupFunc func(actx *cordis.Context, a Agent) (func() error, error)

// Overlays is the per-agent scoped composition installed through
// SetOverlays during the creation window (dsh childCtx.tools.restrict /
// childCtx.tools.register + scoped systemPrompt sections and contexts,
// adapted to per-agent overlays — see docs/migration.md §11.2.1).
type Overlays struct {
	// ScopedTools are child-scoped tool definitions merged over the global
	// registry (dsh childCtx.tools.register, e.g. report /
	// structured_output). They are always visible to the agent, regardless
	// of ToolAllow/ToolDeny. Keyed by internal name; the loop presents them
	// in sorted-key order for determinism.
	ScopedTools map[string]*tools.ToolDefinition
	// ToolAllow/ToolDeny restrict the GLOBAL registry view (dsh
	// tools.restrict): allow keeps only the named global tools; deny
	// removes them. One visibility — a filtered tool vanishes from the
	// prompt AND refuses to execute.
	ToolAllow []string
	ToolDeny  []string
	// ExtraPrompt lines are appended in order to the assembled system
	// prompt (dsh scoped systemPrompt sections/contexts, e.g. the
	// subagent:delegation context, a shadowing deployment:persona, tool
	// guidance).
	ExtraPrompt []string
}

// FollowupAgent extends Agent with the delivery operations the subagent
// continuation manager needs (dsh Agent.followup/inject/steer) plus the
// goal-round-driver's batched followups. The loop agent implements it; a
// factory-created agent that does not cannot serve continuable children
// or self-driving goal rounds.
type FollowupAgent interface {
	Agent
	// Followup is the dedicated entry point for synthetic next-turn
	// messages (goal continuation rounds, in particular). It shares
	// Followup(msg llm.Message) on Agent; consumers that already
	// satisfy Agent can call the inherited method directly.
	// Inject records one user message in the session log without waking a
	// turn (dsh Agent.inject): a later turn still sees it through the
	// surface fold. Used for settlement notices to a parent in teardown
	// and 'quiet' report delivery.
	Inject(msg llm.Message) error
	// Steer queues one message into a RUNNING agent's inbox so its current
	// turn claims it at the next step boundary (dsh Agent.steer): several
	// children settling together cost one step, not one turn each. On an
	// idle agent it falls back to Send.
	Steer(msg llm.Message) error
	// SetOverlays installs the per-agent scoped tool/prompt composition.
	SetOverlays(o Overlays) error
}

// CreateAgentOptions are the options for a new agent (dsh CreateAgentOptions
// subset). The subagent seam extends it with durable lineage fields
// (ParentSession/Origin/DelegationDepth), an inherited Seed, the
// pre-publication Setup, and the caller Signal.
type CreateAgentOptions struct {
	ID              string
	Provider        string
	Model           string
	ReasoningEffort string
	// MaxTokens is the per-turn output token budget; 0 means the loop
	// default (dsh AgentOptions.maxTokens).
	MaxTokens int
	// SystemPrompt is the agent's own instruction text (appended to the
	// global system-prompt assembly; scoped prompt sections arrive in a
	// later phase).
	SystemPrompt string
	Cwd          string
	// ParentSession is the durable direct-parent session id (dsh
	// childSessionMeta.parentSession).
	ParentSession string
	// Origin classifies the session's product origin ("subagent").
	Origin string
	// DelegationDepth is the durable recursion depth stamped into the
	// header (dsh childSessionMeta.delegationDepth).
	DelegationDepth int
	// Seed is the inherited completed-turn prefix staged into the child
	// session before any child work (dsh CreateAgentOptions.seed).
	Seed []session.Event
	// SeedLineage is how many leading Seed events are the inherited
	// parent prefix (dsh header.seedLength); -1 (the default) means all
	// of Seed. The subagent seam sets it explicitly when the creation
	// seed carries child-owned events (a continuable descriptor) after
	// the prefix.
	SeedLineage int
	// Setup composes the child inside its creation window, before
	// publication. An error rolls the creation back.
	Setup SetupFunc
	// Signal is caller-owned cancellation; observed before publication
	// work begins.
	Signal context.Context
	// SubagentDepth is the runtime delegation depth (dsh
	// AgentOptions.subagentDepth); the persisted header is the monotone
	// floor.
	SubagentDepth int
	// AgentPreset is the agent-presets id to mount on this agent
	// during the creation Setup window (dsh ComposeAgent(presetId?)).
	// Empty means "no preset joined"; the registry then applies the
	// configured default (settings "agent-presets.default"), or bare
	// agent when no default is configured. Phase 1 兜底: the Go
	// host currently mounts the same plugin rows in the host
	// composition; this field is the wire-side handle the front-end
	// `AgentPresetSeat` already calls session.create with. Phase 2
	// wires the registry to Mount() during Setup.
	AgentPreset string
}

// ResumeOptions extends Resume for the continuation manager's cold resume:
// explicit provider/model overrides recovered from the durable descriptor
// (falling back to the log's last request/header), and a pre-publication
// Setup.
type ResumeOptions struct {
	Provider string
	Model    string
	Setup    SetupFunc
	Signal   context.Context
}

// AgentFactory creates live agents (dsh AgentFactory). The agent-loop plugin
// registers its implementation via SetFactory.
type AgentFactory interface {
	// CreateAgent builds one live agent on the agent-scoped context. The
	// session for opts.ID is already prepared by the registry.
	CreateAgent(actx *cordis.Context, opts CreateAgentOptions) (Agent, error)
	// Resume re-creates an agent for an existing session (persistence lands
	// in Phase 2; the slice refuses unknown sessions).
	Resume(actx *cordis.Context, id string) (Agent, error)
}

// AgentRegistry is the ctx service "agents" (dsh AgentRegistry).
type AgentRegistry struct {
	ctx *cordis.Context

	mu        sync.RWMutex
	factory   AgentFactory
	agents    map[string]Agent
	disposers map[string]func() error // per-agent setup disposers, run at Dispose
}

// NewRegistry creates the service bound to ctx.
func NewRegistry(ctx *cordis.Context) *AgentRegistry {
	return &AgentRegistry{ctx: ctx, agents: map[string]Agent{}, disposers: map[string]func() error{}}
}

// SetFactory registers the agent factory (dsh AgentRegistry.setFactory; the
// loop registers itself here).
func (r *AgentRegistry) SetFactory(f AgentFactory) {
	r.mu.Lock()
	r.factory = f
	r.mu.Unlock()
}

// Create prepares a session and builds a live agent (dsh
// AgentRegistry.create). The agent context is an isolated subtree of owner.
// An existing session is reused (the web session.create reconnect path, and
// agent rebuilds) — see CreateWith for the fail-loud creation transaction
// the subagent seam uses.
func (r *AgentRegistry) Create(owner *cordis.Context, opts CreateAgentOptions) (Agent, error) {
	r.mu.RLock()
	f := r.factory
	r.mu.RUnlock()
	if f == nil {
		return nil, fmt.Errorf("agents: no factory registered")
	}

	store, ok := cordis.GetAs[*session.Store](owner, "sessions")
	if !ok {
		return nil, fmt.Errorf("agents: sessions service missing")
	}
	// 会话已存在（如服务重启后 resume、或 agent 重建）时复用既有会话：
	// Prepare 会整体覆盖 st.sessions[id]，把历史日志与 cwd 一起丢掉。
	sess, exists := store.Get(opts.ID)
	if !exists {
		sess = store.Prepare(opts.ID, session.PrepareOptions{Cwd: opts.Cwd})
	} else {
		closeInterruptedTurn(owner, sess)
	}

	// The agent-scoped context: an isolated subtree keyed by the agent id.
	actx := owner.IsolateShared("agents", opts.ID)

	a, err := f.CreateAgent(actx, opts)
	if err != nil {
		store.Dispose(opts.ID)
		return nil, err
	}
	r.mu.Lock()
	r.agents[opts.ID] = a
	r.mu.Unlock()
	_ = sess
	cordis.EmitScoped(actx, AgentCreated, actx.ScopeFilter("agents"), CreatedPayload{Agent: a, SessionID: opts.ID, Source: "create"})
	cordis.EmitScoped(actx, AgentSessionStart, actx.ScopeFilter("agents"), SessionStartPayload{Agent: a, Source: "create"})
	return a, nil
}

// closeInterruptedTurn balances a session an agent is about to own: a turn
// the previous owner never ended (the process died mid-turn) gets its
// synthetic closers (dsh agent-loop resume: interruptedTurnClosers), or the
// next request would carry tool calls without results.
func closeInterruptedTurn(owner *cordis.Context, sess *session.Session) {
	n, err := sess.CloseInterruptedTurn()
	switch {
	case err != nil:
		owner.Logger().Warn("agents: closing the interrupted turn failed", "session", sess.ID(), "err", err)
	case n > 0:
		owner.Logger().Info("agents: closed an interrupted turn", "session", sess.ID(), "events", n)
	}
}

// CreateWith is the full creation transaction (dsh
// AgentRegistry.create with meta/seed/setup/signal): it reserves the
// session id (an existing agent or session fails loud — a reserved id is a
// caller error, dsh enter() collision semantics), stages the seed and
// header lineage, runs Setup in the unpublished creation window, and only
// then publishes the agent. Any failure before publication rolls the
// creation back: no registry entry, no session, no agent/created event.
func (r *AgentRegistry) CreateWith(owner *cordis.Context, opts CreateAgentOptions) (Agent, error) {
	if opts.Signal != nil {
		select {
		case <-opts.Signal.Done():
			return nil, fmt.Errorf("agents: create %q aborted before publication", opts.ID)
		default:
		}
	}
	r.mu.RLock()
	_, taken := r.agents[opts.ID]
	f := r.factory
	r.mu.RUnlock()
	if taken {
		return nil, fmt.Errorf("agents: agent %q already exists", opts.ID)
	}
	if f == nil {
		return nil, fmt.Errorf("agents: no factory registered")
	}

	store, ok := cordis.GetAs[*session.Store](owner, "sessions")
	if !ok {
		return nil, fmt.Errorf("agents: sessions service missing")
	}
	if _, exists := store.Get(opts.ID); exists {
		return nil, fmt.Errorf("agents: session %q already exists", opts.ID)
	}
	lineage := opts.SeedLineage
	if lineage < 0 {
		lineage = len(opts.Seed)
	}
	sess := store.PrepareWithSeed(opts.ID, session.PrepareOptions{
		Cwd:             opts.Cwd,
		ParentSession:   opts.ParentSession,
		Origin:          opts.Origin,
		DelegationDepth: opts.DelegationDepth,
		Seed:            opts.Seed,
	}, lineage)

	actx := owner.IsolateShared("agents", opts.ID)
	a, err := f.CreateAgent(actx, opts)
	if err != nil {
		store.Dispose(opts.ID)
		return nil, err
	}
	// Phase 2: mount the requested agent-presets composition before
	// the caller-defined Setup runs. dsh equivalent: composeAgent()
	// in api/session-controller/src/agent.ts. We resolve the preset
	// id (explicit > settings default > bare), mount its rows, and
	// stamp the resolved id onto the session header so the projection
	// layer can read it.
	presetID, headerPreset, mountDispose, err := mountPresetIfRequested(actx, opts)
	if err != nil {
		store.Dispose(opts.ID)
		_ = a.Cancel()
		return nil, err
	}
	if headerPreset != "" {
		sess.SetAgentPreset(headerPreset)
	}
	var disposer func() error
	if mountDispose != nil {
		// Mount must run before any caller Setup. Disposal runs after
		// the caller's disposer (LIFO order).
		disposer = mountDispose
	}
	if opts.Setup != nil {
		if opts.Signal != nil {
			select {
			case <-opts.Signal.Done():
				if disposer != nil {
					_ = disposer()
				}
				store.Dispose(opts.ID)
				return nil, fmt.Errorf("agents: create %q aborted before publication", opts.ID)
			default:
			}
		}
		var userDispose func() error
		userDispose, err = opts.Setup(actx, a)
		if err != nil {
			if disposer != nil {
				_ = disposer()
			}
			store.Dispose(opts.ID)
			_ = a.Cancel()
			return nil, err
		}
		// Compose: caller disposer runs first, then mount disposer.
		if disposer != nil {
			if userDispose != nil {
				prev := userDispose
				userDispose = func() error { _ = prev(); return disposer() }
			} else {
				userDispose = disposer
			}
		}
		disposer = userDispose
	}
	_ = presetID
	r.mu.Lock()
	r.agents[opts.ID] = a
	if disposer != nil {
		r.disposers[opts.ID] = disposer
	}
	r.mu.Unlock()
	_ = sess
	cordis.EmitScoped(actx, AgentCreated, actx.ScopeFilter("agents"), CreatedPayload{Agent: a, SessionID: opts.ID, Source: "create"})
	cordis.EmitScoped(actx, AgentSessionStart, actx.ScopeFilter("agents"), SessionStartPayload{Agent: a, Source: "create"})
	return a, nil
}

// Resume rebuilds an agent from its durable session log (dsh
// AgentRegistry.resume): the log is loaded through sessionPersistence,
// restored into the live session store, and the agent options (provider /
// model) are recovered from the last request/header event.
func (r *AgentRegistry) Resume(owner *cordis.Context, id string) (Agent, error) {
	return r.ResumeWith(owner, id, ResumeOptions{})
}

// ResumeWith is Resume with explicit overrides and a pre-publication Setup
// (the continuation manager's cold resume): explicit provider/model win
// over the log's last request/header, and Setup runs in the unpublished
// window — an error leaves no registry entry.
func (r *AgentRegistry) ResumeWith(owner *cordis.Context, id string, ro ResumeOptions) (Agent, error) {
	r.mu.RLock()
	live, ok := r.agents[id]
	r.mu.RUnlock()
	if ok {
		return live, nil
	}
	if ro.Signal != nil {
		select {
		case <-ro.Signal.Done():
			return nil, fmt.Errorf("agents: resume %q aborted before publication", id)
		default:
		}
	}
	r.mu.RLock()
	f := r.factory
	r.mu.RUnlock()
	if f == nil {
		return nil, fmt.Errorf("agents: no factory registered")
	}

	pst, ok := cordis.GetAs[*persistence.Store](owner, "sessionPersistence")
	if !ok {
		return nil, fmt.Errorf("agents: sessionPersistence service missing")
	}
	sess, err := pst.LoadCached(id)
	if err != nil {
		return nil, fmt.Errorf("agents: resume %q: %w", id, err)
	}

	store, ok := cordis.GetAs[*session.Store](owner, "sessions")
	if !ok {
		return nil, fmt.Errorf("agents: sessions service missing")
	}
	store.Restore(sess)
	// Adopt the restored session into persistence so its future checkpoints
	// write (restored sessions never fire session/created).
	pst.Track(sess)
	closeInterruptedTurn(owner, sess)
	// 会话已 live：摘除冷解析缓存（dsh retire 语义——旧解析不得遮蔽）。
	pst.Release(id)

	// Recover the model routing from the log's last request/header;
	// explicit overrides (the subagent descriptor) win.
	opts := CreateAgentOptions{ID: id, Cwd: sess.Header().Cwd, Provider: ro.Provider, Model: ro.Model}
	if opts.Provider == "" {
		p, m, e, ok := FoldLastRequestConfig(sess)
		if !ok {
			return nil, fmt.Errorf("agents: resume %q: log has no request/header", id)
		}
		opts.Provider, opts.Model, opts.ReasoningEffort = p, m, e
	}

	actx := owner.IsolateShared("agents", id)
	a, err := f.CreateAgent(actx, opts)
	if err != nil {
		return nil, err
	}
	var disposer func() error
	if ro.Setup != nil {
		if ro.Signal != nil {
			select {
			case <-ro.Signal.Done():
				_ = a.Cancel()
				return nil, fmt.Errorf("agents: resume %q aborted before publication", id)
			default:
			}
		}
		disposer, err = ro.Setup(actx, a)
		if err != nil {
			_ = a.Cancel()
			return nil, err
		}
	}
	r.mu.Lock()
	r.agents[id] = a
	if disposer != nil {
		r.disposers[id] = disposer
	}
	r.mu.Unlock()
	cordis.EmitScoped(actx, AgentCreated, actx.ScopeFilter("agents"), CreatedPayload{Agent: a, SessionID: id, Source: "resume"})
	cordis.EmitScoped(actx, AgentSessionStart, actx.ScopeFilter("agents"), SessionStartPayload{Agent: a, Source: "resume"})
	return a, nil
}

// Get resolves a live agent by id.
func (r *AgentRegistry) Get(id string) (Agent, bool) {
	r.mu.RLock()
	a, ok := r.agents[id]
	r.mu.RUnlock()
	return a, ok
}

// List returns the live agents (snapshot).
func (r *AgentRegistry) List() []Agent {
	r.mu.RLock()
	out := make([]Agent, 0, len(r.agents))
	for _, a := range r.agents {
		out = append(out, a)
	}
	r.mu.RUnlock()
	return out
}

// estAgentBytes is the rough Go-heap cost of one Agent (per-fiber context +
// ReactLoopAgent state + inbox + per-agent plugin subtree). The 50 KB
// figure is conservative — a live agent with its own session (1k events)
// is ~1.5 MB; an idle agent (no session yet) is ~5-100 KB. Diagnostic
// surface; never the hot path.
const estAgentBytes = 50 * 1024

// Bytes estimates the AgentRegistry's Go-heap footprint (per-agent fiber
// + plugin subtree, ignoring the agent's own session — that's surfaced
// separately via session.Store.Bytes()). Cheap O(N_agents).
func (r *AgentRegistry) Bytes() int64 {
	r.mu.RLock()
	n := int64(len(r.agents))
	r.mu.RUnlock()
	return n * estAgentBytes
}

// Dispose removes an agent and fires agent/disposed. The setup disposer (if
// any) runs first — setup registrations never outlive the agent (dsh
// handle.dispose → scope disposals).
func (r *AgentRegistry) Dispose(id string) error {
	r.mu.Lock()
	a, ok := r.agents[id]
	var disposer func() error
	if ok {
		delete(r.agents, id)
		disposer = r.disposers[id]
		delete(r.disposers, id)
	}
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("agents: unknown agent %q", id)
	}
	if disposer != nil {
		if err := disposer(); err != nil {
			// 记录但不阻断处置（dsh 作用域处置失败不保留 agent）。
			r.ctx.Logger().Warn("agent setup disposer failed", "agent", id, "error", err)
		}
	}
	if err := a.CancelWithCause(AgentCancelCause{Kind: "disposed"}); err != nil {
		// Cancellation best-effort; the loop tolerates an already-idle agent.
		_ = err
	}
	cordis.EmitScoped(a.Ctx(), AgentDisposed, a.Ctx().ScopeFilter("agents"), DisposedPayload{AgentID: id})
	return nil
}

func init() { loader.Register("agent", Plugin()) }

// Plugin provides the agents service (dsh: AgentRegistry extends Service).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "agent",
		Inject: []string{"sessions"},
		Apply: func(ctx *cordis.Context, config any) error {
			if _, ok := ctx.Get("sessions"); !ok {
				return fmt.Errorf("agent: sessions service missing")
			}
			_, err := ctx.Provide("agents", NewRegistry(ctx), nil)
			return err
		},
	}
}
