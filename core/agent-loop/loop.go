// Package agentloop is the Go port of @deepseek-ai/dsh-agent-loop: the
// ReactLoopAgent turn/step state machine and the AgentFactory registered on
// the agents service.
package agentloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/attachment"
	"go-harness/core/compaction"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/settings"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/wire"
)

// phaseKind is the internal agent state machine (Phase 1 subset; the
// dsh "maintenance" phase was previously collapsed to "idle" — see the
// Phase 4 schedule port note in core/agent/agent.go:107). The public
// Status() still surfaces only "idle" / "running"; phaseMaintenance maps
// to "idle" so the wire contract stays unchanged for existing listeners.
type phaseKind int

const (
	phaseIdle phaseKind = iota
	phaseRunning
	phaseMaintenance
)

// attachmentResolveImage adapts attachment.Store.ReadBytes to the
// ResolveImage callback shape expected by the LLM encoders (see
// llm.GenerateOptions.ResolveImage). Returns nil when no Store is
// mounted — the encoders will then refuse any image content block
// with a UNSUPPORTED_CONTENT error.
func attachmentResolveImage(actx *cordis.Context) func(attachmentID string) ([]byte, string, error) {
	if actx == nil {
		return nil
	}
	store := attachment.Provider(actx)
	if store == nil {
		return nil
	}
	return func(id string) ([]byte, string, error) {
		raw, mime, err := store.ReadBytes(actx.Std(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: id})
		if err != nil {
			return nil, "", err
		}
		return raw, string(mime), nil
	}
}

// attachmentResolveFilePath resolves a file block's read-only stored
// path through the attachment store (dsh request assembly resolvePath);
// nil when no file-capable store is mounted.
func attachmentResolveFilePath(actx *cordis.Context) func(attachmentID, name string, bytes int) (string, bool) {
	if actx == nil {
		return nil
	}
	files := attachment.Files(attachment.Provider(actx))
	if files == nil {
		return nil
	}
	return func(id, name string, bytes int) (string, bool) {
		path, err := files.FilePath(attachment.FileAttachmentRef{AttachmentID: id, Name: name, Bytes: int64(bytes)})
		return path, err == nil
	}
}

// Turn end reasons (dsh TurnEndReason subset; the subagent seam folds these
// into its stop-reason vocabulary).
const (
	TurnReasonCompleted = "completed"
	TurnReasonCancelled = wire.Canceled
	TurnReasonError     = "error"
	TurnReasonMaxTokens = "max-tokens"
	// TurnReasonBlocked ends a turn whose step a pre-step gate rejected
	// (dsh TurnEndReason {kind: 'blocked'}).
	TurnReasonBlocked = "blocked"
)

// TurnEndReason is the wire shape for `turn/end {reason: ...}` payloads
// (dsh TurnEndReason / TurnEndReasonMap in
// packages/core/session/src/types.ts:147-172). The Kind field is the JSON
// discriminator (e.g. "aborted", "error") so the dsh front-end's
// conversation-nodes/turn-error.ts:33,62 match predicate can branch on a
// JSON object instead of a bare string. Cause / Error are emitted only
// when populated (omitempty) — completed / max-tokens reasons stay free
// of empty fields.
type TurnEndReason struct {
	Kind  string                  `json:"kind"`
	Cause *agent.AgentCancelCause `json:"reason,omitempty"` // only for "aborted"
	Error *llm.LlmFailure         `json:"error,omitempty"`  // only for "error"
}

// turnEndCompleted is the {kind: "completed"} payload (default success).
func turnEndCompleted() TurnEndReason {
	return TurnEndReason{Kind: TurnReasonCompleted}
}

// turnEndAborted wraps an AgentCancelCause as
// {kind: "aborted", reason: <cause>} — the cancel-mid-turn reason. A zero
// cause falls back to {Kind: "user"} (the default for Cancel() without
// arguments).
func turnEndAborted(cause agent.AgentCancelCause) TurnEndReason {
	if cause.Kind == "" {
		cause.Kind = "user"
	}
	return TurnEndReason{Kind: TurnReasonCancelled, Cause: &cause}
}

// abortedReason is turnEndAborted of the latest cancel cause. cancelImpl
// writes the cause under mu from the canceller's goroutine while the turn
// runs, so the turn reads it under mu too (never call it with mu held).
func (a *ReactLoopAgent) abortedReason() TurnEndReason {
	a.mu.Lock()
	cause := a.cancelCause
	a.mu.Unlock()
	return turnEndAborted(cause)
}

// turnEndError wraps an LlmFailure as {kind: "error", error: <failure>}.
// A nil failure degrades to {kind: "error", error: {message, code:
// "UNKNOWN"}} so the front-end never sees a missing error payload.
func turnEndError(failure *llm.LlmFailure) TurnEndReason {
	if failure == nil {
		failure = &llm.LlmFailure{Message: "unknown", Code: "UNKNOWN"}
	}
	return TurnEndReason{Kind: TurnReasonError, Error: failure}
}

// turnEndBlocked is the {kind: "blocked"} payload (a pre-step gate
// rejected the step; no model request was made).
func turnEndBlocked() TurnEndReason {
	return TurnEndReason{Kind: TurnReasonBlocked}
}

// turnEndMaxTokens is the {kind: "max-tokens"} payload (output-token ceiling).
func turnEndMaxTokens() TurnEndReason {
	return TurnEndReason{Kind: TurnReasonMaxTokens}
}

// stepError wraps an LLM failure (or a synthetic non-LLM error) so that
// runTurn can promote it into the structured turn/end payload and the
// ErrorPayload sent on agent/error. The Cause is preserved through
// Unwrap so errors.Is(err, context.Canceled) still detects a cancel
// signal (the LLM stream returns a wrapped context.Canceled when the
// turn cancel func fires mid-stream).
type stepError struct {
	Failure *llm.LlmFailure
	Cause   error
}

func (e *stepError) Error() string {
	if e.Failure != nil && e.Failure.Message != "" {
		return e.Failure.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "agent-loop step error"
}

func (e *stepError) Unwrap() error { return e.Cause }

// DefaultLegacyMaxSteps is the historical go-harness hard cap on a
// turn's tool-call rounds (9b178fe wire shape), retained as a
// reference value for callers that want to opt back in. The dsh
// parity default is 0 (no cap) — set `legacyMaxSteps: 10` in
// cordis.yml to restore the 9b178fe behavior. dsh upstream has no
// built-in turn budget (README §"No built-in turn budget") and leaves
// runaway-turn protection to an agent/turn-stopping listener.
const DefaultLegacyMaxSteps = 10

// ReactLoopAgent is one live agent: a turn/step state machine that assembles
// the request, streams the model response, executes requested tool calls,
// and loops until a step produces no tool calls (the dsh ReactLoopAgent).
type ReactLoopAgent struct {
	id     string
	actx   *cordis.Context
	sess   *session.Session
	llmrt  *llm.LlmRuntime
	toolls *tools.ToolRuntime
	prompt *systemprompt.SystemPrompt
	// requestContext tracks the newest logged request/context (route
	// metadata: provider, model, context window) — request_context.go.
	requestContext requestContextTracker
	// systemProjection decides how a rendered system prompt reaches the
	// surface fold without owning the commit (dsh
	// SystemPromptProjection.project). See core/system-prompt/
	// projection.go — the first prompt appends a head node, identical
	// text is a noop, and changed text replaces the head in place so
	// the FE inspectSystemPrompt fold never accumulates stale
	// system-message entries.
	systemProjection *systemprompt.SystemPromptProjection
	opts             agent.CreateAgentOptions
	// selection is the per-agent ModelSelectionRef installed by the
	// factory's InstallModelSelection call. The host session-controller
	// later calls ref.SetFallback(...) to inject a settings-live getter
	// (dsh selection.current:3); handleSessionSelectModel calls ref.Set(...)
	// for the explicit-pick half (dsh selection.current:1). Both reach
	// the next turn through the agent/request waterfall listener attached
	// at construction time — see Factory.CreateAgent.
	selection *agent.ModelSelectionRef
	// overlays is the per-agent scoped tool/prompt composition (dsh
	// childCtx.tools.restrict/register + scoped systemPrompt sections,
	// adapted to per-agent overlays — docs/migration.md §11.2.1).
	overlays agent.Overlays

	// spliceMu orders inbox mutations (inbox.go); acquire it before a.mu,
	// never while holding a.mu. spliceQueue holds recorded splices not yet
	// appended to the session log; spliceFlushing marks an active drain.
	spliceMu       sync.Mutex
	spliceQueueMu  sync.Mutex
	spliceQueue    []InboxSplice
	spliceFlushing bool

	mu    sync.Mutex
	phase phaseKind // idle | running | maintenance (status derives from this)
	// inbox is next-turn work (Send/Followup); a turn boundary claims one
	// message (dsh). Mutated only through the durable splice helpers.
	inbox    []llm.Message
	held     []llm.Message
	admitted map[string]bool // protected prompt RPC IDs, including completed and discarded
	// nextStep is steered work (Steer), claimed at the running turn's next
	// step boundary. dsh keeps the two lists apart (inbox next-step vs
	// next-turn): only steered work extends a running turn; a follow-up
	// waits for the turn to end and opens the next one.
	nextStep   []llm.Message
	idle       chan struct{}
	steerCh    chan struct{} // 运行中回合的 steer 唤醒（dsh Agent.steer）
	turn       int
	step       int
	turnCancel context.CancelFunc
	// maintenanceAbort cancels the per-maintenance context handed to
	// RunMaintenance's fn (Phase 4 schedule port; dsh AbortSignal → Go
	// context.Context). Cancel/CancelKeepInbox/CancelKeepInboxWithCause
	// and Dispose trigger it so the maintenance task can observe
	// mid-flight shutdown. nil when no maintenance task is running.
	maintenanceAbort context.CancelFunc
	// parked 记录"回合开跑前收到的取消"：下一个回合在认领后立即以
	// canceled 结束（dsh cancel 语义——dispose 竞态下消息不得跑进模型）。
	parked bool
	// parkKeep 是 keepInbox: true 的开跑前取消（dsh interrupt 语义）：
	// 下一个回合把认领的消息放回队列并以 canceled 结束，队列等下一次
	// 唤醒继续。
	parkKeep bool
	// cancelCause 是最近一次 cancel 的 AgentCancelCause；runTurn 把它
	// 写进 turn/end {reason: {kind: "aborted", reason: <cause>}}。zero
	// 值在 runTurn 写 turn-end 时退化为 {Kind: "user"}。
	cancelCause agent.AgentCancelCause
	finish      string // 本回合模型流的 finish reason（max-tokens 判定）
	// aborting marks the current activity (turn or maintenance) as
	// canceled — dsh phase.abort.signal.aborted. Reset when a new
	// activity starts.
	aborting bool
	// wakeRequested latches a wake that arrived while the activity could
	// not deliver it — during maintenance, or after the running turn was
	// aborted (dsh phase.wakeRequested). The activity's end replays it when
	// input is still pending.
	wakeRequested bool

	// assistantAttemptCounter is the attached-Session-local counter that
	// composes each LlmAttemptId (`<sessionId>:<attempt>`). Increments
	// once per runStep; reset on agent replacement.
	//
	// assistantStreamRevision is the Agent-lifecycle-local monotone
	// counter the AssistantStreamAttempt allocates on every published
	// frame (start / chunk / end). Replacement Agents restart at 1.
	// Both follow dsh `assistantAttemptCounter` and
	// `assistantStreamRevision` on packages/core/agent/src/agent.ts:380-387.
	assistantAttemptCounter int
	assistantStreamRevision int
}

// NewReactLoopAgent builds a live agent. For a resumed session, the
// turn/step counters recover from the log so the next turn continues the
// sequence.
func NewReactLoopAgent(actx *cordis.Context, sess *session.Session, llmrt *llm.LlmRuntime, toolls *tools.ToolRuntime, prompt *systemprompt.SystemPrompt, opts agent.CreateAgentOptions) *ReactLoopAgent {
	a := &ReactLoopAgent{
		id:               opts.ID,
		actx:             actx,
		sess:             sess,
		llmrt:            llmrt,
		toolls:           toolls,
		prompt:           prompt,
		systemProjection: systemprompt.NewSystemPromptProjection(),
		opts:             opts,
		phase:            phaseIdle,
		idle:             make(chan struct{}),
	}
	for _, ev := range sess.Events() {
		switch ev.Type {
		case "turn/start":
			if turn, ok := eventIntField(ev, "turn"); ok && turn > a.turn {
				a.turn = turn
			}
		case "step/start":
			if step, ok := eventIntField(ev, "step"); ok && step > a.step {
				a.step = step
			}
		}
	}
	// Pending input survives restarts (dsh durable inbox): rebuild both
	// lists from the recorded splices. A resumed agent does not wake on its
	// own — the next send or steer claims them (dsh parity).
	a.admitted = make(map[string]bool)
	pending := foldInboxWithIDs(sess.Events(), a.admitted)
	a.inbox, a.nextStep, a.held = pending.NextTurn, pending.NextStep, pending.Held
	return a
}

// eventIntField extracts an int field from a session event's data.
func eventIntField(ev session.Event, field string) (int, bool) {
	m, ok := ev.Data.(map[string]any)
	if !ok {
		return 0, false
	}
	return losslessjson.Int(m[field])
}

// checkpoint persists the session before a durability boundary. The call
// site owns the blocking IO (runStep runs in the turn goroutine, never under
// the scheduler lock).
func (a *ReactLoopAgent) checkpoint() {
	pst, ok := cordis.GetAs[*persistence.Store](a.actx, "sessionPersistence")
	if !ok {
		return
	}
	if err := pst.Checkpoint(a.id); err != nil {
		a.actx.Logger().Error("session checkpoint failed", "session", a.id, "error", err)
	}
}

// ID returns the agent id.
func (a *ReactLoopAgent) ID() string { return a.id }

// Ctx returns the agent-scoped context.
func (a *ReactLoopAgent) Ctx() *cordis.Context { return a.actx }

// Session returns the agent's session.
func (a *ReactLoopAgent) Session() *session.Session { return a.sess }

// Options returns the creation options.
func (a *ReactLoopAgent) Options() agent.CreateAgentOptions { return a.opts }

// Selection returns the per-agent ModelSelectionRef attached by the factory
// at construction time (see Factory.CreateAgent). Nil only when the factory's
// InstallModelSelection call failed — the agent still runs but model changes
// won't take effect until the caller manually installs the hook.
func (a *ReactLoopAgent) Selection() *agent.ModelSelectionRef { return a.selection }

// Status reports the live status. The dsh "maintenance" phase collapses
// to "idle" so the wire contract stays unchanged for existing listeners
// (see Phase 4 schedule port — core/agent/agent.go:107).
func (a *ReactLoopAgent) Status() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase == phaseRunning {
		return "running"
	}
	return "idle"
}

// WhenIdle returns a channel closed when the current turn finishes.
func (a *ReactLoopAgent) WhenIdle() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idle
}

// Cancel aborts the running turn (the LLM signal and tool signals derive
// from the turn context). A cancel that arrives before any turn opened
// parks the next turn: it ends canceled immediately after claiming (dsh
// cancel semantics — a disposed child must never run its queued work).
func (a *ReactLoopAgent) Cancel() error {
	return a.cancelImpl(false, agent.AgentCancelCause{Kind: "user"})
}

// CancelWithCause is Cancel with an explicit AgentCancelCause (dsh
// Agent.cancel with a typed reason). The cause is captured onto the agent
// and recorded in the next turn/end event so the front-end can render the
// cancellation origin.
func (a *ReactLoopAgent) CancelWithCause(cause agent.AgentCancelCause) error {
	return a.cancelImpl(false, cause)
}

// cancelImpl implements both Cancel / CancelWithCause (keepInbox=false) and
// CancelKeepInbox / CancelKeepInboxWithCause (keepInbox=true). A cancel that
// arrives before the turn registered its cancel func parks the next turn:
// keepInbox=false marks disposed (messages discarded), keepInbox=true marks
// interrupt (messages returned to inbox). The cause is always recorded —
// even when zero, so a later turn/end writer doesn't need a separate
// fallback path.
//
// Phase 4 (schedule port): when the agent is in maintenance, the cancel
// signal also cancels the maintenance task's context so fn can observe
// mid-flight shutdown. A maintenance task holding the claim is otherwise
// the same as an idle agent from the cancel-park perspective — a turn
// has not started, so the cancel is recorded for the next turn only if
// a maintainer transitions the agent back to idle and a new turn is
// then claimed. Today this is unused (maintenance is short-lived), but
// the hook is in place so a long-running maintenance task can be aborted.
func (a *ReactLoopAgent) cancelImpl(keepInbox bool, cause agent.AgentCancelCause) error {
	a.mu.Lock()
	cancel := a.turnCancel
	var maintenanceAbort context.CancelFunc
	if a.phase == phaseMaintenance {
		maintenanceAbort = a.maintenanceAbort
	}
	// Park only a turn that was launched but has not registered its cancel
	// func yet. An idle agent has no activity to abort (dsh cancel on idle):
	// parking it would kill the NEXT turn the user starts.
	if cancel == nil && maintenanceAbort == nil && a.phase == phaseRunning {
		if keepInbox {
			a.parkKeep = true
		} else {
			a.parked = true
		}
	}
	a.cancelCause = cause
	if a.phase != phaseIdle {
		a.aborting = true
		if !keepInbox {
			// dsh cancel without keepInbox also drops a latched wake.
			a.wakeRequested = false
		}
	}
	a.mu.Unlock()
	if !keepInbox {
		a.drainPending(cause.Kind == "disposed")
	}
	if cancel != nil {
		cancel()
	}
	if maintenanceAbort != nil {
		maintenanceAbort()
	}
	return nil
}

// Send queues a user message; an idle agent starts a turn immediately, a
// running agent claims it at the next turn boundary (dsh Agent.send).
// Phase 4 (schedule port): an agent in maintenance also enqueues rather
// than starting a turn — RunMaintenance is the canonical owner of the
// idle phase, and the maintenance task decides what to do (e.g. fold +
// dispatch). The end-of-maintenance defer does NOT auto-reclaim on
// inbox non-empty (Phase 4 keeps that surface narrow; ScheduleRuntime
// itself drives the next claim).
func (a *ReactLoopAgent) Send(msg llm.Message) error {
	if err := a.admitPrompt(msg); err != nil {
		return err
	}
	afterAbort := a.wakingAfterAbort()
	a.splice(InboxNextTurn, -1, 0, []llm.Message{msg}, false)
	a.emitInboxInserted(msg)
	return a.wakeFor(afterAbort)
}

// wakingAfterAbort classifies a waking input before it is queued (dsh
// send's wakingAfterAbort): input arriving while the current activity is
// already aborted cannot join it, so it waits for the next turn and latches
// its wake for replay.
func (a *ReactLoopAgent) wakingAfterAbort() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.phase != phaseIdle && a.aborting
}

// wake starts a driver for pending input when the agent is idle.
func (a *ReactLoopAgent) wake() error { return a.wakeFor(false) }

// wakeFor starts a driver for pending input when the agent is idle (dsh
// wakeDriver); otherwise it latches the wake when the activity cannot deliver
// it. When the fiber cannot start (teardown race) the pending input is
// discarded and the agent returns to idle.
func (a *ReactLoopAgent) wakeFor(afterAbort bool) error {
	a.mu.Lock()
	if a.phase != phaseIdle {
		// Maintenance and aborted drivers cannot deliver the wake: latch it
		// for replay when the activity ends (dsh wakeDriver). A live driver
		// claims queued work itself; disposal never latches.
		if a.cancelCause.Kind != "disposed" && (a.phase == phaseMaintenance || afterAbort) {
			a.wakeRequested = true
		}
		a.mu.Unlock()
		return nil
	}
	if len(a.inbox)+len(a.nextStep) == 0 {
		a.mu.Unlock()
		return nil
	}
	a.phase = phaseRunning
	a.idle = make(chan struct{})
	a.aborting = false
	a.wakeRequested = false
	a.mu.Unlock()
	a.emitStatus("running")

	err := a.actx.Go(func(ctx context.Context) error {
		a.runTurn(ctx)
		return nil
	})
	if err != nil {
		a.drainPending(true)
		a.mu.Lock()
		a.phase = phaseIdle
		close(a.idle)
		a.mu.Unlock()
		a.emitStatus("idle")
		return err
	}
	return nil
}

// Followup queues a synthetic user message for the next turn (dsh
// Agent.followup). Today this is a stable alias of Send — enqueue on a
// running agent, wake a turn on an idle one — but the dedicated method
// lets the loop evolve the semantics (driver batched reservations,
// idempotent retries) without churning every caller. The goal-round-driver
// uses this for continuation rounds carrying a Source.Metadata
// goalId/revision/round.
func (a *ReactLoopAgent) Followup(msg llm.Message) error {
	return a.Send(msg)
}

// RemoveInboxItem drops one queued message by id and fires
// agent/inbox/removed (dsh session.updateQueue action {kind:'remove'}).
// Returns true when a matching message was found and removed; false
// when no inbox entry has that id (the controller surfaces that as
// session/queue-item-not-found).
//
// Concurrency: the per-agent mutex serializes against Send's append
// path; a turn-start claim running concurrently with remove may have
// already drained the target message — the caller (session-controller)
// treats that as a benign no-op since the user intent was satisfied.
func (a *ReactLoopAgent) RemoveInboxItem(id string) bool {
	a.spliceMu.Lock()
	target, idx, removed, ok := a.locateLocked(id)
	if ok {
		a.spliceLocked(target, idx, 1, nil, true)
	}
	a.spliceMu.Unlock()
	if !ok {
		return false
	}
	a.flushSplices()
	// Emit OUTSIDE the locks — cordis listeners may call back into the loop
	// (e.g. a goal-round-driver that re-reserves after a drop).
	go a.emitInboxRemoved(removed)
	return true
}

// EditInboxItem rewrites the content blocks of one queued message and
// fires agent/inbox/edited (dsh session.updateQueue action
// {kind:'edit'}). Returns true when a matching message was found and
// edited; false otherwise. The Message.ID and Source are preserved
// across the edit — only Content is replaced.
//
// Concurrency: same as RemoveInboxItem.
func (a *ReactLoopAgent) EditInboxItem(id string, content []llm.ContentBlock) bool {
	a.spliceMu.Lock()
	target, idx, m, ok := a.locateLocked(id)
	if ok {
		m.Content = content
		// dsh inbox.replace: one splice replacing the occurrence in place.
		a.spliceLocked(target, idx, 1, []llm.Message{m}, true)
	}
	a.spliceMu.Unlock()
	if !ok {
		return false
	}
	a.flushSplices()
	go a.emitInboxEdited(m)
	return true
}

// SteerInboxItem moves one queued next-turn message into the running turn's
// next step (dsh session.updateQueue action {kind:'steer'}: inbox.remove +
// agent.steer). found reports whether any pending occurrence has that id;
// steered is false when the occurrence is already steered work or the agent
// is not running (dsh session/steer-unavailable). Fires agent/inbox/removed
// then agent/inbox/inserted, the same pair dsh's remove + steer produce.
func (a *ReactLoopAgent) SteerInboxItem(id string) (found, steered bool) {
	a.spliceMu.Lock()
	target, idx, msg, ok := a.locateLocked(id)
	if !ok {
		a.spliceMu.Unlock()
		return false, false
	}
	a.mu.Lock()
	running := a.phase == phaseRunning
	a.mu.Unlock()
	if target != InboxNextTurn || !running {
		a.spliceMu.Unlock()
		return true, false
	}
	a.spliceLocked(InboxNextTurn, idx, 1, nil, true)
	a.spliceLocked(InboxNextStep, -1, 0, []llm.Message{msg}, false)
	a.mu.Lock()
	select {
	case a.steerCh <- struct{}{}:
	default:
	}
	a.mu.Unlock()
	a.spliceMu.Unlock()
	a.flushSplices()
	_ = a.actx.Go(func(ctx context.Context) error {
		a.emitInboxRemoved(msg)
		a.emitInboxInserted(msg)
		return nil
	})
	return true, true
}

// InboxSnapshot returns a copy of the pending work — steered messages
// first, then next-turn ones (claim order) — for callers that need to
// introspect queue state (the session.updateQueue L1 test uses it to
// verify the post-mutation inbox). The returned slice is a defensive
// copy so callers cannot mutate the live state.
func (a *ReactLoopAgent) InboxSnapshot() []llm.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]llm.Message, 0, len(a.nextStep)+len(a.inbox))
	out = append(out, a.nextStep...)
	return append(out, a.inbox...)
}

// SeedInboxForTest appends messages to a.inbox without starting a
// turn. Test-only helper (file-local convention) — production code
// uses Send/Steer/Followup which route through the agent phase
// machine and trigger inbox-inserted events. Bypassing the phase
// check is acceptable for L1 testing because the test runs with
// the LLM replaced by a stub adapter that never actually emits.
func (a *ReactLoopAgent) SeedInboxForTest(msgs []llm.Message) {
	a.splice(InboxNextTurn, -1, 0, msgs, false)
}

// RunMaintenance claims the idle phase exclusively for a synthetic
// task (dsh Agent.runMaintenance, packages/core/agent-loop/src/
// agent.ts:157-177). See Agent.RunMaintenance in core/agent/agent.go
// for the full contract.
//
// Concurrency: the per-agent mutex serializes phase transitions. Send /
// Followup / Steer observe phase != phaseIdle and enqueue rather than
// starting a turn; another RunMaintenance observes phase ==
// phaseMaintenance and synchronously returns ErrMaintenanceBusy. The
// claim is held until fn returns — at which point the phase reverts to
// phaseIdle and the new a.idle channel is closed, releasing any
// WhenIdle() waiters.
//
// The function is SYNCHRONOUS — fn runs in the caller's goroutine and
// RunMaintenance returns whatever fn returns. Callers that need to
// observe the task asynchronously should wrap fn in a goroutine
// themselves and use a channel to retrieve the result. The schedule
// runtime (Phase 4) wants synchronous claim/run/release semantics so it
// can decide whether to arm the next timer without race windows.
func (a *ReactLoopAgent) RunMaintenance(fn func(ctx context.Context) (bool, error)) (bool, error) {
	a.mu.Lock()
	if a.phase != phaseIdle {
		a.mu.Unlock()
		return false, agent.ErrMaintenanceBusy
	}
	a.phase = phaseMaintenance
	a.aborting = false
	a.wakeRequested = false
	abortCtx, abortCancel := context.WithCancel(context.Background())
	a.maintenanceAbort = abortCancel
	maintenanceDone := make(chan struct{})
	a.idle = maintenanceDone
	a.mu.Unlock()

	defer func() {
		// Release the maintenance claim; close the new a.idle so any
		// WhenIdle() waiter unblocks. The abort context is canceled
		// after the phase transition so fn cannot observe the
		// cancellation before the lock-protected fields are stable.
		a.mu.Lock()
		a.phase = phaseIdle
		a.maintenanceAbort = nil
		close(maintenanceDone)
		// A wake that arrived during maintenance was latched; replay it
		// when input is still pending (dsh runMaintenance finally). Input
		// queued without a wake stays for its owner.
		replay := a.wakeRequested && len(a.inbox)+len(a.nextStep) > 0 && a.cancelCause.Kind != "disposed"
		a.wakeRequested = false
		a.aborting = false
		a.mu.Unlock()
		if replay {
			_ = a.wake()
		}
		abortCancel()
	}()

	return fn(abortCtx)
}

// CancelKeepInbox aborts only the running turn and preserves parked inbox
// work (dsh Agent.cancel with keepInbox: true — the subagent interrupt
// path). An idle agent is an accepted no-op. A cancel that wins the race
// before the turn registered its cancel func parks the queue instead: the
// turn ends canceled and the claimed messages return to the inbox.
func (a *ReactLoopAgent) CancelKeepInbox() error {
	return a.cancelImpl(true, agent.AgentCancelCause{Kind: "user"})
}

// CancelKeepInboxWithCause is CancelKeepInbox with an explicit
// AgentCancelCause; for example {Kind: "parent"} when a parent agent
// interrupts a subagent.
func (a *ReactLoopAgent) CancelKeepInboxWithCause(cause agent.AgentCancelCause) error {
	return a.cancelImpl(true, cause)
}

// SetOverlays installs the per-agent scoped tool/prompt composition (dsh
// child creation-window registrations, per-agent overlay adaptation).
func (a *ReactLoopAgent) SetOverlays(o agent.Overlays) error {
	a.mu.Lock()
	a.overlays = o
	a.mu.Unlock()
	return nil
}

// Inject records one user message in the session log without waking a turn
// (dsh Agent.inject). A later turn still sees it through the surface fold —
// the inbox queue is only for messages not yet in the log, so the log
// itself IS the delivery.
func (a *ReactLoopAgent) Inject(msg llm.Message) error {
	a.sess.Append("user/message", msg)
	return nil
}

// Steer queues one message on the next-step list (dsh Agent.steer): a
// running turn claims it at its next step boundary (several children
// settling together cost one step, not one turn each); an idle agent wakes
// and its new turn claims it; an agent in maintenance keeps it queued.
//
// The durable splice record and agent/inbox/inserted are published
// asynchronously via actx.Go so Steer is safe to call from inside a cordis
// event listener (e.g. agent/turn-stopping, where cordis.Serial holds the
// scheduler lock — a synchronous session append / EmitScoped would
// deadlock). The in-memory queue is updated synchronously; the loop's next
// claim drains any record still queued, so the log keeps mutation order.
func (a *ReactLoopAgent) Steer(msg llm.Message) error {
	if err := a.admitPrompt(msg); err != nil {
		return err
	}
	// Steering an aborted turn is impossible; the input opens the next turn
	// instead and latches its wake (dsh send's wakingAfterAbort).
	afterAbort := a.wakingAfterAbort()
	target := InboxNextStep
	if afterAbort {
		target = InboxNextTurn
	}
	a.spliceMu.Lock()
	a.spliceLocked(target, -1, 0, []llm.Message{msg}, false)
	a.spliceMu.Unlock()
	a.mu.Lock()
	if a.phase == phaseRunning {
		select {
		case a.steerCh <- struct{}{}:
		default:
		}
	}
	a.mu.Unlock()
	msgCopy := msg
	if err := a.actx.Go(func(ctx context.Context) error {
		a.flushSplices()
		a.emitInboxInserted(msgCopy)
		return nil
	}); err != nil {
		a.flushSplices()
	}
	return a.wakeFor(afterAbort)
}

// resolveTool resolves one model-requested name through the per-agent view:
// scoped overlays win, then the global registry filtered by allow/deny
// (dsh scoped tools.restrict — one visibility, filtered tools vanish from
// the prompt AND refuse execution).
func (a *ReactLoopAgent) resolveTool(name string) *tools.ToolDefinition {
	if d, ok := a.overlays.ScopedTools[name]; ok {
		return d
	}
	if len(a.overlays.ToolAllow) > 0 && !containsStr(a.overlays.ToolAllow, name) {
		return nil
	}
	if len(a.overlays.ToolDeny) > 0 && containsStr(a.overlays.ToolDeny, name) {
		return nil
	}
	d, ok := a.toolls.Get(name)
	if !ok {
		return nil
	}
	if d.VisibleTo != nil && !d.VisibleTo(a.id) {
		return nil
	}
	return d
}

// ResolveTool is the agent's own view of one tool name (dsh
// `tools.get(name, agent)`): nil when the agent cannot see it.
func (a *ReactLoopAgent) ResolveTool(name string) *tools.ToolDefinition { return a.resolveTool(name) }

// toolSchemas is the model-facing tool list: global registry (filtered)
// then scoped overlays (sorted by name for determinism).
func (a *ReactLoopAgent) toolSchemas() []llm.ToolSchema {
	global := a.toolls.List()
	scopedNames := make([]string, 0, len(a.overlays.ScopedTools))
	for name := range a.overlays.ScopedTools {
		scopedNames = append(scopedNames, name)
	}
	slices.Sort(scopedNames)
	out := make([]llm.ToolSchema, 0, len(global)+len(scopedNames))
	for _, s := range global {
		d := a.resolveTool(s.Name)
		if d == nil {
			continue
		}
		if d.SchemaFor != nil {
			if scoped := d.SchemaFor(a.id); scoped != nil {
				s.Description, s.Parameters = scoped.Description, scoped.Parameters
			}
		}
		out = append(out, s)
	}
	for _, name := range scopedNames {
		d := a.overlays.ScopedTools[name]
		out = append(out, llm.ToolSchema{Name: d.Name, Description: d.Description, Parameters: d.Parameters})
	}
	return out
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// runTurn drives one turn: claim the inbox, then loop steps until a step
// requests no tool calls (dsh ReactLoopAgent.turn).
func (a *ReactLoopAgent) runTurn(ctx context.Context) {
	// turnReason 是 defer 需要知道的回合结局：completed + 尾随消息
	// （steer 恰落在收尾窗口）时再起一个回合认领，而不是让消息滞留
	// inbox 直到下一次显式唤醒。
	routeStopped := false
	turnReason := turnEndCompleted()
	defer func() {
		a.mu.Lock()
		a.turnCancel = nil
		pending := len(a.inbox)+len(a.nextStep) > 0
		// A wake latched while this turn was aborting replays now (dsh
		// kick's finally: wakeRequested && inbox.hasPending → wakeDriver).
		replay := turnReason.Kind != TurnReasonCompleted && a.wakeRequested && pending && a.cancelCause.Kind != "disposed"
		a.wakeRequested = false
		if ((turnReason.Kind == TurnReasonCompleted || routeStopped) && !a.aborting && ctx.Err() == nil && pending) || replay {
			a.aborting = false
			// 仍有待处理输入（每条 follow-up 各开一回合、收尾窗口的
			// steer）：驱动不歇、直接开下一回合。idle 通道保持不关——
			// agent 从未空闲，WhenIdle 等到真正空闲（dsh whenIdle 循环到
			// activity 稳定）；下一回合的收尾负责关闭它。
			a.mu.Unlock()
			if err := a.actx.Go(func(ctx context.Context) error {
				a.runTurn(ctx)
				return nil
			}); err != nil {
				// fiber 已不可再注册（teardown 竞态）：不得留下
				// running + 未关闭 idle 的孤儿——复位，队列等下一次
				// 显式 Send 认领。
				a.mu.Lock()
				a.phase = phaseIdle
				close(a.idle)
				a.mu.Unlock()
				a.emitStatus("idle")
			}
			return
		}
		a.phase = phaseIdle
		a.aborting = false
		close(a.idle)
		a.mu.Unlock()
		a.emitStatus("idle")
	}()

	turnCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.turnCancel = cancel
	a.steerCh = make(chan struct{}, 1)
	a.finish = ""
	a.mu.Unlock()

	a.turn++
	// step 是回合内计数：LegacyMaxSteps（opt-in）约束一个回合的工具循环，
	// 累计跨回合步数不得把新回合误杀（resume 恢复的是历史回合步数）。
	a.step = 0
	a.sess.Append("turn/start", map[string]any{"turn": a.turn})

	// Read the opt-in legacy step cap once at turn start (Factory is the
	// ctx-level "agentLoop" service; the field is immutable after Apply).
	// Read the legacy step cap once at turn start (Factory is the
	// ctx-level "agentLoop" service; the field is immutable after Apply).
	// 0 = dsh parity default (no cap; runaway-turn protection is the
	// agent/turn-stopping listener's job). Set
	// `legacyMaxSteps: DefaultLegacyMaxSteps` (or any N>0) in
	// cordis.yml to opt into the 9b178fe STEP_LIMIT fallback.
	legacyMaxSteps := 0
	if f, ok := cordis.GetAs[*Factory](a.actx, "agentLoop"); ok && f != nil {
		legacyMaxSteps = f.LegacyMaxSteps()
	}

	a.mu.Lock()
	parked := a.parked
	parkKeep := a.parkKeep
	a.parked = false
	a.parkKeep = false
	a.mu.Unlock()
	if parked {
		// Disposal may race registration of the driver. Preserve guarded
		// prompts in either cancellation path.
		a.mu.Lock()
		disposed := a.cancelCause.Kind == "disposed"
		a.mu.Unlock()
		a.drainPending(disposed)
		turnReason = a.abortedReason()
		a.sess.Append("turn/end", map[string]any{"turn": a.turn, "reason": turnReason})
		return
	}
	if parkKeep {
		// 开跑前的中断（keepInbox）：不认领，队列原样保留，回合以
		// canceled 结束——下一次唤醒续跑同一队列。
		turnReason = a.abortedReason()
		a.sess.Append("turn/end", map[string]any{"turn": a.turn, "reason": turnReason})
		return
	}
	// Claim the turn's first step (dsh ReactLoopInbox.claim): every steered
	// message, then ONE queued follow-up — each follow-up opens its own
	// turn; the rest wait for the following turn boundaries.
	msgs := a.claimBatch(true)
	a.emitInboxClaimed(msgs)
	if len(msgs) == 0 {
		a.sess.Append("turn/end", map[string]any{"turn": a.turn, "reason": turnEndCompleted()})
		return
	}
	// user/message logging is deferred to runStep (dsh parity — claimed
	// messages are visible to the pre-step waterfall but are NOT in the
	// session log until the step proceeds; the goal-round-driver's race
	// fence rejects before logging, so rejected messages never enter the
	// log and never reach the surface fold).

	turnReason = turnEndCompleted()
	// stepClaimed is the per-step inbox batch that drove each runStep call.
	// Step 1 claims the turn-start batch (`msgs`); later steps claim a
	// steered batch (or nil when nothing was steered this iteration). The
	// batch is surfaced to agent/pre-step listeners so the goal-round-driver
	// can validate its reservation race fence.
	var expected agent.ModelSelection
	stepClaimed := msgs
	for {
		// steer 认领（dsh 运行中回合的下一步批量认领）：忙碌父代理的
		// 结算通知在此合入当前回合，而不是各开一个回合。
		select {
		case <-a.steerCh:
			// Only steered work joins the running turn; follow-ups stay
			// queued for the next one.
			steered := a.claimBatch(false)
			a.emitInboxClaimed(steered)
			// steered messages are logged inside runStep after the
			// pre-step waterfall passes; the user's existing semantical
			// comment "合入当前回合，而不是各开一个回合" still holds —
			// the surface fold picks them up at this step's LLM call.
			stepClaimed = append(stepClaimed, steered...)
		default:
		}
		if turnCtx.Err() != nil {
			a.restoreClaimed(stepClaimed, nil)
			turnReason = a.abortedReason()
			break
		}
		if legacyMaxSteps > 0 && a.step >= legacyMaxSteps {
			a.restoreClaimed(stepClaimed, nil)
			// Opt-in legacy hard cap (cordis.yml
			// `agentLoop.legacyMaxSteps: N>0`). Not a dsh upstream
			// concept — dsh README §"No built-in turn budget" makes
			// runaway-turn protection the agent/turn-stopping
			// listener's job. This branch is the go-harness escape
			// hatch for deployments that want belt-and-suspenders
			// STEP_LIMIT before they get a turn-stopping listener in
			// place. Off by default.
			limitMsg := fmt.Sprintf(
				"agent-loop: turn exceeded %d steps without producing a final assistant message",
				legacyMaxSteps,
			)
			limitFailure := &llm.LlmFailure{Message: limitMsg, Code: "STEP_LIMIT"}
			turnReason = turnEndError(limitFailure)
			a.emitError(limitFailure, limitMsg)
			break
		}
		more, err := a.runStep(turnCtx, stepClaimed, &expected)
		// consume: the next iteration starts with no claim unless steer
		// fires; otherwise stepClaimed would leak the previous step's batch.
		stepClaimed = nil
		if err != nil && errors.Is(err, agent.ErrStepBlocked) {
			turnReason = turnEndBlocked()
			break
		}
		if err != nil {
			var stopped *routeStop
			routeStopped = errors.As(err, &stopped)
			var se *stepError
			if errors.As(err, &se) {
				if se.Failure != nil {
					turnReason = turnEndError(se.Failure)
					a.emitError(se.Failure, se.Failure.Message)
				} else if errors.Is(err, context.Canceled) {
					// Stream was canceled (user Stop / parent interrupt /
					// hook). runStep already wrote the interrupted
					// assistant/message + step/end; turn-end closes the
					// boundary.
					turnReason = a.abortedReason()
					a.emitError(nil, "turn canceled")
				} else {
					// runStep returned a stepError without a structured
					// Failure — the LLM stream errored mid-flight with
					// a raw adapter error (e.g. network / rate-limit /
					// upstream-503). Synthesize an INTERNAL failure so
					// the wire-shape turn/end reason carries the real
					// error message instead of the previous
					// "unknown" / "UNKNOWN" degradation that swallowed
					// every non-LLM-adapter error behind a generic
					// code.
					cause := se.Cause
					msg := "turn failed"
					if cause != nil {
						msg = cause.Error()
					}
					failure := &llm.LlmFailure{Message: msg, Code: "INTERNAL"}
					turnReason = turnEndError(failure)
					a.emitError(failure, msg)
				}
			} else {
				// Same as above for non-stepError returns — keep the
				// error message visible to the front-end.
				failure := &llm.LlmFailure{Message: err.Error(), Code: "INTERNAL"}
				turnReason = turnEndError(failure)
				a.emitError(failure, err.Error())
			}
			break
		}
		// 回合继续条件：本步有工具调用，或运行中 steer 了新消息（dsh
		// ReactLoopAgent 的 inbox 批量认领：steer 消息让回合多跑一步，
		// 而不是各开一个回合）。
		a.mu.Lock()
		pending := len(a.nextStep) > 0
		a.mu.Unlock()
		// A completed answer with steers for a different route is not
		// an interrupted tool execution. Finish here and let the next turn
		// pick up the steers separately from any ordinary queued turn.
		if !more && pending && expected.Provider != "" && !sameRoute(a.selection.Current(), expected) {
			steered := a.claimBatch(false)
			a.restoreClaimed(steered, nil)
			break
		}
		if !more && !pending {
			// dsh agent.ts:303-308 — fire agent/turn-stopping so a
			// listener can Steer the next step or throw to end the turn
			// with error. The loop is the canonical extension point for
			// runaway-turn policies (dsh README §"No built-in turn
			// budget"). Mirror the upstream order: signal.check →
			// dispatch.serial → signal.check → inbox re-check → break.
			if turnCtx.Err() != nil {
				turnReason = a.abortedReason()
				break
			}
			if _, err := cordis.Serial(a.actx, agent.TurnStoppingEvent, &agent.TurnStoppingPayload{
				Agent:  a,
				Turn:   a.turn,
				Signal: turnCtx,
			}); err != nil {
				// listener 抛错 → turn 以 error 收尾（dsh
				// contract-regressions:347-372）；wire code 走
				// UNKNOWN（上游 catch-all 把所有非 LlmError 映射到
				// UNKNOWN，dsh parity）。
				failure := &llm.LlmFailure{Message: err.Error(), Code: "UNKNOWN"}
				turnReason = turnEndError(failure)
				a.emitError(failure, err.Error())
				break
			}
			if turnCtx.Err() != nil {
				turnReason = a.abortedReason()
				break
			}
			// dsh workspace-changes 的 turn-stopping 监听器（锁外适配）：
			// 在 turn/end 之前记录本回合的文件改动。
			if hook, ok := cordis.GetAs[agent.TurnStoppingHook](a.actx, agent.TurnStoppingHookService); ok {
				hook.TurnStopping(turnCtx, a.sess.ID(), a.turn)
			}
			// listener 可能 Steer 了新消息；再看一次 inbox。
			a.mu.Lock()
			pending = len(a.nextStep) > 0
			a.mu.Unlock()
			if !pending {
				break
			}
		}
	}
	// 模型流在 max-tokens 截止：回合未完成（dsh TurnEndReason
	// 'max-tokens'；子代理 stop reason 依赖此判定）。
	if turnReason.Kind == TurnReasonCompleted && a.finish == llm.FinishMaxTokens {
		turnReason = turnEndMaxTokens()
	}
	a.sess.Append("turn/end", map[string]any{"turn": a.turn, "reason": turnReason})
	// Durability at the turn boundary (the dsh session-checkpoint-policy
	// equivalent; the pre-request checkpoint happens inside runStep).
	a.checkpoint()
}

// maxImageOffloadRounds bounds the offload/retry loop; each successful
// round offloads at least one more occurrence, so real sessions converge
// long before it.
const maxImageOffloadRounds = 64

// fitRequestImages applies the route's request image budget before the
// request is logged (dsh route-local IMAGE_OFFLOAD_REQUIRED → agent/request-
// error → compaction-image-offload records image/offload → retry). The check
// is deterministic from the request messages, so Go runs it ahead of the
// provider call: no failed attempt is logged and no retry budget is spent.
// A listener's retry must carry a Repair that makes progress; otherwise the
// failure ends the step like any request error.
func (a *ReactLoopAgent) fitRequestImages(ctx context.Context, opts *llm.GenerateOptions) error {
	budget := a.llmrt.MaxRequestImageBytes(opts.Provider, opts.Model)
	for round := 0; ; round++ {
		need := llm.RequiredImageOffload(opts.Messages, budget)
		if need == 0 {
			return nil
		}
		failure := llm.ImageOffloadFailure(need, budget)
		action, err := cordis.Waterfall(a.actx, agent.RequestErrorEvent, &agent.RequestErrorPayload{
			Agent: a, Turn: a.turn, Step: a.step, Provider: opts.Provider, Failure: failure, Signal: ctx,
		}, func() (*agent.RequestErrorAction, error) {
			return &agent.RequestErrorAction{Kind: "continue"}, nil
		})
		if err != nil {
			return err
		}
		if action == nil || action.Kind != "retry" || action.Repair == nil || round >= maxImageOffloadRounds || !action.Repair() {
			return &stepError{Failure: failure}
		}
		opts.Messages = a.sess.Surface()
	}
}

// emitError fires agent/error with the structured failure (when the error
// originated in the LLM adapter) plus the human-readable message. Failure
// may be nil for non-LLM errors (pre-step / request waterfall / prompt
// assembly / out-of-loop Go panics); Err falls back to err.Error() in that
// case.
func (a *ReactLoopAgent) emitError(failure *llm.LlmFailure, message string) {
	errMsg := message
	if errMsg == "" && failure != nil {
		errMsg = failure.Message
	}
	payload := agent.ErrorPayload{
		AgentID: a.id,
		Err:     errMsg,
		Turn:    a.turn,
		Step:    a.step,
	}
	if failure != nil {
		payload.Failure = failure
	}
	cordis.EmitScoped(a.actx, agent.AgentError, a.actx.ScopeFilter("agents"), payload)
}

// emitStatus fires agent/status with the new status value (dsh
// packages/core/agent-loop/src/agent.ts:113-120 setPhase parity).
//
// The 4 call sites are guaranteed transitions — callers manage the
// a.phase field under a.mu for atomicity with inbox / idle chan, then
// release the lock before calling this:
//
//   - Send L203 (running): reached only after L194 early-return confirms
//     the prior phase was phaseIdle
//   - Send L214 (idle rollback): actx.Go failure right after L199 set
//     phase=phaseRunning — flipping back to phaseIdle is a real transition
//   - defer L356 / L363 (idle, end-of-turn): defer runs only after
//     runTurn, which only runs after Send transitioned to phaseRunning,
//     so flipping back to phaseIdle is a real transition
//
// We do NOT guard inside emitStatus (re-checking a.phase == next
// inside this helper would see the post-assignment value and skip the
// emit) — dsh's setPhase has the same shape: it writes the new phase
// then emits unconditionally when called as a transition.
//
// emitStatus must be called WITHOUT holding a.mu — listeners that
// re-read a.Status() back must not block on the mutex.
func (a *ReactLoopAgent) emitStatus(next string) {
	a.actx.Logger().Debug("agent/status emit", "agentID", a.id, "next", next)
	cordis.EmitScoped(a.actx, agent.AgentStatus,
		a.actx.ScopeFilter("agents"),
		agent.StatusPayload{AgentID: a.id, Status: next})
}

// emitInboxInserted fires agent/inbox/inserted for a single message just
// appended to a.inbox. Must be called WITHOUT holding a.mu.
func (a *ReactLoopAgent) emitInboxInserted(msg llm.Message) {
	cordis.EmitScoped(a.actx, agent.AgentInboxInserted,
		a.actx.ScopeFilter("agents"),
		agent.InboxInsertedPayload{AgentID: a.id, Message: msg})
}

// emitInboxClaimed fires agent/inbox/claimed for the batch just drained
// from a.inbox (turn-start claim or steered batch). No-op when the batch
// is empty (the goal-round-driver only acts on non-empty batches). Must
// be called WITHOUT holding a.mu.
func (a *ReactLoopAgent) emitInboxClaimed(msgs []llm.Message) {
	if len(msgs) == 0 {
		return
	}
	cordis.EmitScoped(a.actx, agent.AgentInboxClaimed,
		a.actx.ScopeFilter("agents"),
		agent.InboxClaimedPayload{AgentID: a.id, Messages: msgs})
}

// emitInboxDiscarded fires agent/inbox/discarded for a single message that
// was claimed but will not be processed (today: the parked-before-turn
// path; future: the pre-step fence's per-message reject). Must be called
// WITHOUT holding a.mu.
func (a *ReactLoopAgent) emitInboxDiscarded(msg llm.Message) {
	cordis.EmitScoped(a.actx, agent.AgentInboxDiscarded,
		a.actx.ScopeFilter("agents"),
		agent.InboxDiscardedPayload{AgentID: a.id, Message: msg})
}

// emitInboxRemoved fires agent/inbox/removed for a single message that
// was dropped from a.inbox by RemoveInboxItem (dsh session.updateQueue
// action {kind:'remove'}). Async via the caller (RemoveInboxItem spawns
// a goroutine) so the per-agent mutex can be released promptly.
func (a *ReactLoopAgent) emitInboxRemoved(msg llm.Message) {
	cordis.EmitScoped(a.actx, agent.AgentInboxRemoved,
		a.actx.ScopeFilter("agents"),
		agent.InboxRemovedPayload{AgentID: a.id, Message: msg})
}

// emitInboxEdited fires agent/inbox/edited for a single message whose
// content was rewritten by EditInboxItem (dsh session.updateQueue
// action {kind:'edit'}). Async via the caller; see emitInboxRemoved.
func (a *ReactLoopAgent) emitInboxEdited(msg llm.Message) {
	cordis.EmitScoped(a.actx, agent.AgentInboxEdited,
		a.actx.ScopeFilter("agents"),
		agent.InboxEditedPayload{AgentID: a.id, Message: msg})
}

// restoreClaimed pushes the non-rejected messages of a claimed batch back
// onto the front of a.inbox, so the next turn claims them. skipIDs is the
// listener's fence (pre.Reject). Rejected messages (those whose ID appears
// in skipIDs AND exists in claimed) are NOT pushed back AND NOT logged
// (the deferred user/message logging in runStep ensures they never reached
// the session log); restoreClaimed fires agent/inbox/discarded for them so
// driver-side listeners can react (e.g. goal-round-driver writes goal/
// block when its reservation fence rejects a stale round).
//
// Empty claimed is a no-op. Empty skipIDs (listener returned error without
// setting Reject) pushes the whole batch back — best-effort recovery when
// the listener error was a transient failure rather than a deliberate
// fence.
//
// caller-side ordering: emit Discarded BEFORE pushing survivors back to
// inbox, so a listener that observes one event can't see the survivors in
// the inbox before the dropped messages have been announced.
func (a *ReactLoopAgent) restoreClaimed(claimed []llm.Message, skipIDs []string) {
	if len(claimed) == 0 {
		return
	}
	skip := make(map[string]struct{}, len(skipIDs))
	for _, id := range skipIDs {
		if id != "" {
			skip[id] = struct{}{}
		}
	}
	// Emit Discarded for the rejected ones first (caller-side ordering
	// guarantee — see doc comment).
	for _, m := range claimed {
		if _, drop := skip[m.ID]; drop {
			a.emitInboxDiscarded(m)
		}
	}
	rest := make([]llm.Message, 0, len(claimed))
	for _, m := range claimed {
		if _, drop := skip[m.ID]; drop {
			continue
		}
		rest = append(rest, m)
	}
	if len(rest) == 0 {
		return
	}
	a.splice(InboxNextTurn, 0, 0, rest, false)
}

// runStep performs one model call plus the tool executions it requested
// (dsh ReactLoopAgent.step). Returns true when tool calls demand another
// step. claimed is the per-step inbox batch that drove this step (turn-start
// claim on step 1, steered batch on later steps, nil when no new messages
// were claimed this step); it is surfaced to agent/pre-step listeners so
// the goal-round-driver can validate its reservation race fence.
//
// user/message events for `claimed` are appended to the session log HERE,
// after the pre-step waterfall passes (dsh parity — the TS dsh defers
// inbox-claim logging until after the pre-step fence so rejected messages
// never reach the surface fold). The fenced pre-step is the goal-round-
// driver's race fence; today no other listener sets Reject, but the seam
// is in place.
func (a *ReactLoopAgent) runStep(ctx context.Context, claimed []llm.Message, expected *agent.ModelSelection) (bool, error) {
	a.step++
	a.sess.Append("step/start", map[string]any{"turn": a.turn, "step": a.step})

	var err error
	claimed, err = a.splitRoutes(claimed, expected)
	if err != nil {
		return false, err
	}

	// 1. Assemble the system prompt (system-prompt/assemble waterfall).
	// Pass a.id so per-agent dynamic text functions (e.g. plan-mode's
	// plan:policy section) can decide whether to render for this
	// particular session. Static-text sections ignore agentID.
	promptText, err := a.prompt.AssembleFor(a.id)
	if err != nil {
		a.holdProtected(claimed)
		return false, err
	}
	if a.opts.SystemPrompt != "" {
		promptText += "\n\n" + a.opts.SystemPrompt
	}
	// Per-agent scoped prompt overlays (dsh scoped systemPrompt sections /
	// contexts, e.g. the subagent delegation context and shadowing persona).
	if len(a.overlays.ExtraPrompt) > 0 {
		promptText += "\n\n" + strings.Join(a.overlays.ExtraPrompt, "\n\n")
	}

	// 2. agent/pre-step waterfall (listeners may rewrite the prompt and
	// inspect the just-claimed batch).
	pre := &agent.PreStepRequest{
		Agent:    a,
		Turn:     a.turn,
		Step:     a.step,
		Prompt:   promptText,
		Messages: claimed,
		Signal:   ctx,
	}
	if _, err := cordis.Waterfall(a.actx, agent.PreStepEvent, pre, func() (any, error) {
		return nil, nil
	}); err != nil {
		// Listener rejected the step. Restore the non-rejected messages
		// to the front of the inbox so the next turn picks them up;
		// the rejected ones never reach the session log (dsh parity —
		// logging is deferred until after the fence). A blocked step
		// (ErrStepBlocked) drops the whole claim: restoring it would wake
		// the gated session again at once.
		if errors.Is(err, agent.ErrStepBlocked) {
			ids := make([]string, 0, len(claimed))
			for _, m := range claimed {
				ids = append(ids, m.ID)
			}
			a.restoreClaimed(claimed, ids)
			return false, err
		}
		a.restoreClaimed(claimed, pre.Reject)
		return false, err
	}

	// 2.5 Persist the just-claimed user messages (dsh parity — the inbox
	// claim is what made these messages visible to the pre-step waterfall;
	// only after the fence passes do they enter the durable log). On a
	// pre-step rejection above, we returned without logging, so rejected
	// messages never reach the surface fold.
	//
	// Cross-session references (dsh session-reference's prepended pre-step
	// listener, run here outside the scheduler lock): cited sessions are
	// snapshotted into a context message logged right after the citing
	// message. A failure ends the turn like a throwing pre-step listener —
	// non-LlmError → UNKNOWN — and the claim is not logged.
	logged := claimed
	if prep, ok := cordis.GetAs[agent.MessagePreparer](a.actx, agent.MessagePreparerService); ok && len(claimed) > 0 {
		prepared, err := prep.PrepareMessages(ctx, a, claimed)
		if err != nil {
			a.holdProtected(claimed)
			if ctx.Err() != nil {
				return false, &stepError{Cause: context.Canceled}
			}
			return false, &stepError{Failure: &llm.LlmFailure{Message: err.Error(), Code: "UNKNOWN"}}
		}
		logged = prepared
	}
	// Commit point: even reference expansion is still private until this
	// succeeds. Past this point the step owns a fixed target, including
	// during compaction, skill injection and request middleware.
	if err := a.confirmRoute(ctx, claimed, expected); err != nil {
		return false, err
	}
	for _, m := range logged {
		a.sess.Append("user/message", m)
	}

	// 3.5 自动压缩（dsh agent/pre-step pressure hook；Go 侧适配移到 loop
	// 内——§3.1：waterfall 监听器禁止阻塞，而摘要要打一次 LLM 流）。
	if eng, ok := cordis.GetAs[compaction.Engine](a.actx, "compaction"); ok && eng.AutoEnabled() {
		if _, err := eng.CompactIfNeeded(a, compaction.TriggerPressure, ctx); err != nil {
			a.actx.Logger().Warn("step compaction failed; continuing the turn", "error", err)
		}
	}

	// 3. Build the request; agent/request waterfall may rewrite it. Tool
	// names are presented to the model in wire form (transport-independent
	// presentation, dsh agent-tool-presentation); the reverse map resolves
	// them back for execution. The per-agent view (scoped overlays +
	// allow/deny filter) is the source — dsh scoped registry layers.
	schemas := a.toolSchemas()
	// Debug breadcrumb: log the tool catalog the model sees so we can
	// verify dsh parity tools (exit_plan_mode, plan-mode helpers) are
	// included. Plan-mode's exit_plan_mode must always be in the model-
	// facing list — dsh invariant: the prompt section is what changes
	// across plan-mode transitions, not the tool catalog.
	if a.actx != nil {
		names := make([]string, 0, len(schemas))
		for _, s := range schemas {
			names = append(names, s.Name)
		}
		a.actx.Logger().Debug("agent-loop: tool catalog for request", "turn", a.turn, "step", a.step, "count", len(schemas), "has_exit_plan_mode", containsStr(names, "exit_plan_mode"))
	}
	wireTools := make(map[string]string, len(schemas)) // wire name → internal name
	wireSchemas := make([]llm.ToolSchema, 0, len(schemas))
	for _, s := range schemas {
		wire := llm.WireToolName(s.Name)
		wireTools[wire] = s.Name
		wireSchemas = append(wireSchemas, llm.ToolSchema{Name: wire, Description: s.Description, Parameters: s.Parameters})
	}
	opts := &llm.GenerateOptions{
		Provider:        a.opts.Provider,
		Model:           a.opts.Model,
		ReasoningEffort: a.opts.ReasoningEffort,
		Messages:        a.sess.Surface(),
		System:          pre.Prompt,
		Tools:           wireSchemas,
		MaxTokens:       a.opts.MaxTokens,
		Signal:          ctx,
		SessionID:       a.id,
		// Wire the attachment store's ReadBytes as the LLM encoder's
		// image resolver. The agent-loop runs inside the host
		// cordis ctx, so attachment.Provider sees the same Store
		// mount as session.prompt did. nil is the expected
		// pre-Phase-2 default and tells the encoders to refuse image
		// blocks (the adapter gate at piai.go:81 still surfaces
		// UNSUPPORTED_CONTENT when the route lacks image input).
		ResolveImage:    attachmentResolveImage(a.actx),
		ResolveFilePath: attachmentResolveFilePath(a.actx),
	}
	req := &agent.RequestPayload{Agent: a, Turn: a.turn, Step: a.step, Options: opts}
	if _, err := cordis.Waterfall(a.actx, agent.RequestEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		return false, err
	}
	if expected.Provider != "" {
		req.Options.Provider, req.Options.Model, req.Options.ReasoningEffort = expected.Provider, expected.Model, expected.ReasoningEffort
	}
	if err := a.fitRequestImages(ctx, req.Options); err != nil {
		return false, err
	}

	// dsh 形状：{header: {config: {provider, model, reasoningEffort}, tools},
	// reason}。客户端 requestPrompt 回放上下文时读取 header.tools —— 平铺结
	// 构会导致 undefined.tools 崩溃。日志在 agent/request waterfall 之后
	// 写，记录的是实际路由值（含 installModelSelection 的每会话选择），
	// 使 request/header 成为模型选择的耐久事实源（resume / UI 回读依赖它）。
	//
	// Wire contract (dsh surface.ts:149 / web-frontend/packages/core/session/
	// src/surface.js:130): `request/header` MUST omit `header.system`. The
	// front-end canonical-envelope validator throws
	//   "session wire event must omit header.system; use system/message"
	// the moment `Object.hasOwn(header, 'system')` is true — even for an
	// empty string — and the browser then refuses to adopt the event and
	// "历史加载失败" surfaces in the UI. The system prompt is recorded as
	// a sibling `system/message` event below (the dsh canonical carrier
	// (llm/token-meter/projection_breakdown.go) reads from it for
	// systemTokens, and the front-end `inspectSystemPrompt` +
	// `trajectorySystemMessageDefinition` read from it for the
	// trajectory/chat system-prompt card.
	// dsh wire semantics: `reason` classifies the header for the front-end
	// request-prompt fold. Only the session's FIRST request/header ever
	// carries reason="initial" (dsh inspectRequestPrompt classifies the
	// "first complete header" as initial — see
	// web-frontend/packages/client/ui-conversation/tests/request-inspection.
	// client.spec.ts:22). Every subsequent request — including the very
	// first step of later turns within the same session — is reason="change";
	// the fold's showsPrompt gate (`reason !== 'change'`) then renders the
	// system prompt only once per session unless the prompt or tool catalog
	// actually changes (inspectRequestPrompt detects 'system' / 'tools' /
	// 'system-and-tools' and the fold shows those too).
	headerReason := "change"
	if !sessHasPriorRequestHeader(a.sess) {
		headerReason = "initial"
	}
	// System prompt rides on a sibling `system/message` surface event so
	// `request/header` stays wire-valid (the FE canonical-envelope
	// validator rejects header.system on request/header). system/message
	// is in surfaceEligibleTypes (core/session/surface.go), so Append
	// auto-applies surfaceOp:"append" — which is exactly what
	// `inspectSystemPrompt` and `trajectorySystemMessageDefinition`'s
	// buildViewNode gate on (ui-trajectory/.../trajectory-request-header-
	// definition.ts:84). Without surfaceOp:"append" the system-prompt
	// card never renders and `selectedSystemPrompt === ''` surfaces
	// `record.systemPromptMissing` ("本次请求没有系统提示词").
	//
	// Wire shape: {turn, step, message: llm.Message{id, role:"system",
	// content:[{type:"text", text}], source:{kind:"system-prompt"}}}
	// (dsh 0.1.7 session format V4; V3 used {kind:"plugin", plugin:
	// "@deepseek-ai/dsh-system-prompt"}).
	//
	// Bug B fix (plan-mode system-prompt thrash, 2026-09-14): instead of
	// unconditionally appending a fresh system/message each step, route
	// through SystemPromptProjection.project — first render appends a
	// head node, identical text is a noop (the head already carries the
	// rendered text), changed text replaces the head in place. This
	// stops the FE `inspectSystemPrompt` fold from accumulating stale
	// nodes when only plan:policy flips on / off across turns.
	if req.Options.System != "" || a.sess.ReplaceGeneration() == 0 {
		commits := a.systemProjection.Project(a.sess, req.Options.System, systemprompt.SystemPromptDecisionInput{})
		for _, c := range commits {
			data := map[string]any{
				"turn":    a.turn,
				"step":    a.step,
				"message": c.Message,
			}
			if _, err := a.sess.AppendSurface("system/message", data, c.SurfaceOp, c.Sources); err != nil {
				a.actx.Logger().Warn("agent-loop: system-prompt commit failed", "error", err.Error(), "op", c.SurfaceOp.Append || c.SurfaceOp.Replace)
			}
		}
	}
	a.sess.Append("request/header", map[string]any{
		"turn": a.turn, "step": a.step,
		"reason": headerReason,
		"header": map[string]any{
			"config": map[string]any{
				"provider":        req.Options.Provider,
				"model":           req.Options.Model,
				"reasoningEffort": req.Options.ReasoningEffort,
			},
			"tools": req.Options.Tools,
		},
	})
	// Route metadata for the context-occupancy meter (dsh request/context,
	// logged after the header and only when it changed).
	a.logRequestContext(ctx, req.Options.Provider, req.Options.Model)
	// Durability checkpoint BEFORE the model request (dsh
	// session-checkpoint-policy): a crash cannot lose work the model saw.
	a.checkpoint()

	// 4. Stream the response; every chunk is logged (replay fidelity) and
	// assembled into blocks. chunkSeqs captures the seq of every
	// assistant/chunk event so a cancel-mid-stream can attach them to the
	// interrupted assistant/message as sourceEventSeqs.
	//
	// streamAcc folds the same chunks into the compact AssistantStreamRecord
	// sequence that the durable assistant/message (and assistant/attempt,
	// when retry lands) carry as data.stream. The dsh token-meter and
	// session-stats readers (lastAssistantStreamChunk, assistantStreamChunks,
	// joinAssistantStreamText) read data.stream directly off the wire; a
	// missing stream field crashes streamUsage(event.data.stream) on the
	// first folded assistant/message. See
	// llm/llm/assistant_stream_accumulator.go for the parity contract.
	asm := llm.NewBlockAssembler()
	// live folds the same chunks into the compact AssistantStreamRecord
	// sequence AND publishes three-phase AssistantStreamFrames (start /
	// chunk / end) on `agent/assistant-stream` for the FE's
	// ClientAssistantStream reducer to consume as live chunks
	// (web-frontend/packages/client/ui-chat/src/client/conversation-nodes/
	// assistant.ts:234, 298, 312). The browser token-meter reads the
	// durable assistant/message.data.stream the same way the live stream
	// frames are folded, so the compact records carry identical bytes.
	// See core/agent/assistant_stream.go for the parity contract.
	a.assistantAttemptCounter++
	live := agent.NewAssistantStreamAttempt(
		a.sess.ID(), a.assistantAttemptCounter,
		func() int { a.assistantStreamRevision++; return a.assistantStreamRevision },
		a.turn, a.step,
		func(frame agent.AssistantStreamFrame) {
			// Plain Emit (not EmitScoped): the bridge listener in
			// host/typert/controllers/session-controller/plugin.go
			// registers on the host root ctx and the agent's actx is a
			// forked subtree that shares the same tree, so a plain
			// broadcast reaches the bridge. EmitScoped + a root
			// Global:true listener was tried first but the bridge did
			// not fire — keeping the simpler Emit here matches the
			// pattern used for session.SessionEvent.
			cordis.Emit(a.actx, agent.AssistantStreamEvent, agent.AssistantStreamPayload{SessionID: a.sess.ID(), Frame: frame})
		},
	)
	var (
		chunkSeqs    []int64
		usage        *llm.TokenUsage
		finishReason string
		finishFail   *llm.LlmFailure
	)
	live.Start()
	if err := a.llmrt.Stream(a.actx, *req.Options, func(ch llm.StreamChunk) error {
		asm.Add(ch)
		live.Push(ch)
		switch ch.Type {
		case llm.ChunkUsage:
			usage = ch.Usage
		case llm.ChunkFinish:
			finishReason = ch.Reason
			finishFail = ch.Failure
		}
		chunkEv := a.sess.Append("assistant/chunk", map[string]any{"turn": a.turn, "step": a.step, "chunk": ch})
		chunkSeqs = append(chunkSeqs, chunkEv.Seq)
		return nil
	}); err != nil {
		// Cancel-mid-stream: the stream was interrupted before the adapter
		// returned a clean finish. Finalize the streamed prefix as
		// `assistant/message {interrupted: true}` so the front-end can
		// render the "已停止" marker. The dsh invariant
		// (cancel.spec.ts:484-515) is `assistant/message → step/end →
		// turn/end`; we mirror it. A zero Interruption (no streamed text)
		// skips the interrupted message entirely.
		blocks := asm.InterruptedBlocks()
		if len(blocks) > 0 {
			msg := llm.NewAssistantMessage(
				blocks,
				llm.Source{Kind: llm.SourceModel, Provider: opts.Provider, Model: opts.Model},
			)
			data := map[string]any{
				"turn":        a.turn,
				"step":        a.step,
				"message":     msg,
				"interrupted": true,
				"stream":      live.Stream(),
			}
			if usage != nil {
				data["usage"] = usage
			}
			ev, surfErr := a.sess.AppendSurface("assistant/message", data,
				session.SurfaceOp{Append: true}, chunkSeqs)
			if surfErr != nil {
				// Surface fold rejected the interrupted event — log it
				// and continue with step/end. This branch is reached only
				// when the fold state is corrupt; an abandoned step is
				// better than a stuck log.
				a.actx.Logger().Warn("agent-loop: surface fold rejected interrupted message",
					"error", surfErr)
				live.Abandon()
			} else {
				live.Settle("assistant/message", func() int64 { return ev.Seq })
			}
		} else {
			live.Abandon()
		}
		a.sess.Append("step/end", map[string]any{"turn": a.turn, "step": a.step})
		return false, &stepError{Cause: err}
	}
	a.finish = finishReason

	if finishReason == llm.FinishError {
		msg := "model call failed"
		if finishFail != nil && finishFail.Message != "" {
			msg = finishFail.Message
		}
		return false, &stepError{
			Failure: finishFail,
			Cause:   fmt.Errorf("agent-loop: %s", msg),
		}
	}

	if finishReason == llm.FinishAborted {
		a.actx.Logger().Debug("DBG finishReason=FinishAborted", "agent", a.id)
		// The LlmRuntime normalizes a canceled signal into a
		// FinishAborted chunk + nil err (runtime.go:362-365), so this
		// branch is the cancel-mid-stream path whenever the adapter
		// returns an LlmError on ctx.Done() rather than propagating
		// the error directly. We mirror the stream-err branch:
		// finalize the streamed prefix (if any) as
		// assistant/message {interrupted: true}, then write step/end,
		// then return a stepError whose Cause is context.Canceled so
		// runTurn can classify it as aborted (not error).
		blocks := asm.InterruptedBlocks()
		if len(blocks) > 0 {
			msg := llm.NewAssistantMessage(
				blocks,
				llm.Source{Kind: llm.SourceModel, Provider: opts.Provider, Model: opts.Model},
			)
			data := map[string]any{
				"turn":        a.turn,
				"step":        a.step,
				"message":     msg,
				"interrupted": true,
				"stream":      live.Stream(),
			}
			if usage != nil {
				data["usage"] = usage
			}
			ev, surfErr := a.sess.AppendSurface("assistant/message", data,
				session.SurfaceOp{Append: true}, chunkSeqs)
			if surfErr != nil {
				a.actx.Logger().Warn("agent-loop: surface fold rejected interrupted message",
					"error", surfErr)
				live.Abandon()
			} else {
				live.Settle("assistant/message", func() int64 { return ev.Seq })
			}
		} else {
			live.Abandon()
		}
		a.sess.Append("step/end", map[string]any{"turn": a.turn, "step": a.step})
		return false, &stepError{Cause: context.Canceled}
	}

	// 5. Commit the assembled assistant message with its usage.
	msg := llm.NewAssistantMessage(
		asm.Blocks(),
		llm.Source{Kind: llm.SourceModel, Provider: opts.Provider, Model: opts.Model},
	)
	// dsh assistant/message data = {message, usage?, stream}——
	// usage 缺省省略（null 会让客户端的 zod/渲染路径误判）；
	// stream 必填（dsh AssistantStreamAttempt.stream，浏览器
	// token-meter 的 streamUsage / lastAssistantStreamChunk 直接读
	// 这个字段，缺它就 crash）。
	msgData := map[string]any{
		"turn":    a.turn,
		"step":    a.step,
		"message": msg,
		"stream":  live.Stream(),
	}
	if usage != nil {
		msgData["usage"] = usage
	}
	ev := a.sess.Append("assistant/message", msgData)
	live.Settle("assistant/message", func() int64 { return ev.Seq })

	// 6. Execute requested tool calls; any tool call means another step.
	calls := toolCallBlocks(msg.Content)
	for _, c := range calls {
		a.executeToolCall(ctx, c, wireTools)
	}
	a.sess.Append("step/end", map[string]any{"turn": a.turn, "step": a.step})
	return len(calls) > 0, nil
}

// executeToolCall logs tool/call, runs the pipeline, and logs tool/result
// (dsh ReactLoopAgent tool execution + durable log). The model may have
// returned the wire tool name; wireTools resolves it to the internal
// registry name. The per-agent view (scoped overlays + allow/deny filter)
// is the execution authority: a filtered tool refuses execution exactly as
// it vanished from the prompt (dsh tools.restrict one visibility).
func (a *ReactLoopAgent) executeToolCall(ctx context.Context, c llm.ContentBlock, wireTools map[string]string) {
	name := c.CallName
	if internal, ok := wireTools[name]; ok {
		name = internal
	}
	args, err := losslessjson.Unmarshal([]byte(c.Arguments))
	if err != nil {
		args = map[string]any{"__unparseable__": c.Arguments}
	}
	// dsh 形状：tool/call 的 arguments 是模型产出的原始 JSON 字符串（客户端
	// 工具卡渲染时按字符串处理，对象会导致 indexOf 崩溃）。
	a.sess.Append("tool/call", map[string]any{
		"turn": a.turn, "step": a.step, "callId": c.CallID, "name": name, "arguments": c.Arguments,
	})
	input := tools.ExecutionInput{
		CallID:    c.CallID,
		Name:      name,
		Arguments: args,
		AgentID:   a.id,
		Session:   a.sess,
		Signal:    ctx,
	}
	var res tools.ExecutionResult
	def := a.resolveTool(name)
	if def == nil {
		res = a.toolls.RejectUnknown(input)
		err = nil
	} else {
		res, err = a.toolls.ExecuteDef(def, input)
	}
	if err != nil {
		res = tools.ExecutionResult{
			CallID:  c.CallID,
			Name:    c.CallName,
			IsError: true,
			Error:   err.Error(),
			Content: []llm.ContentBlock{llm.NewTextBlock("tool pipeline error: " + err.Error())},
		}
	}
	// dsh 形状：tool/result 的 data 带 message 包装（V4 ToolResultMessage：
	// role=tool、toolCallId、source={kind:'tool',callId}、content）。
	// 客户端节点 match 读 data.message.source —— 平铺结构导致帧管道崩溃。
	trMsg := llm.NewToolResultMessage(c.CallID, res.Content, res.IsError)
	// dsh tool/result data = {callId, name, message}——value 非 dsh 字段
	// 且 null 值会让客户端工具卡渲染路径误判，仅非 nil 时带上。
	trData := map[string]any{
		"turn": a.turn, "step": a.step, "callId": c.CallID, "name": name,
		"message": trMsg,
	}
	if res.Value != nil {
		trData["value"] = res.Value
	}
	// dsh tool/result meta: the card view (read window, edit diff) the
	// client renders and replays from.
	if res.Meta != nil && !res.IsError {
		trData["meta"] = res.Meta
	}
	a.sess.Append("tool/result", trData)
	// dsh agent.ts executeToolCalls acceptContext: committed result
	// contexts wait in the next-step inbox for the step boundary.
	if len(res.AdditionalContexts) > 0 {
		a.splice(InboxNextStep, -1, 0, res.AdditionalContexts, false)
		// runTurn claims next-step work only on a steer signal.
		select {
		case a.steerCh <- struct{}{}:
		default:
		}
	}
}

func toolCallBlocks(blocks []llm.ContentBlock) []llm.ContentBlock {
	var out []llm.ContentBlock
	for _, b := range blocks {
		if b.Type == llm.BlockToolCall {
			out = append(out, b)
		}
	}
	return out
}

// Factory is the AgentFactory implementation (dsh AgentLoop, ctx service
// "agentLoop").
type Factory struct {
	root   *cordis.Context
	llmrt  *llm.LlmRuntime
	toolls *tools.ToolRuntime
	prompt *systemprompt.SystemPrompt
	// legacyMaxSteps is the opt-in hard cap on a turn's tool-call rounds
	// (9b178fe wire shape). 0 = dsh parity default (cordis.yml omits the
	// field) — runaway-turn protection then becomes the
	// agent/turn-stopping listener's job. Set >0 in cordis.yml via the
	// `agentLoop.legacyMaxSteps` config field to enable the STEP_LIMIT
	// fallback.
	legacyMaxSteps int
	// settingsScope is the live settings snapshot for the agent-loop
	// namespace; nil when no settings service is mounted (the Factory
	// falls back to defaultMaxParallelToolCalls in that case). Set by
	// installSettings; read by maxParallelToolCalls.
	settingsScope *settings.Scope
	// maxParallelToolCalls is the live getter for the user-overridable
	// scheduler cap. nil before installSettings runs; callers should fall
	// back to defaultMaxParallelToolCalls when this is nil.
	maxParallelToolCalls func() int
}

// LegacyMaxSteps returns the opt-in hard cap on a turn's tool-call
// rounds. 0 (the dsh parity default — cordis.yml omits
// `agentLoop.legacyMaxSteps`) means no cap, and runaway-turn
// protection is the agent/turn-stopping listener's job (dsh README
// §"No built-in turn budget"). Set `legacyMaxSteps: N>0` in
// cordis.yml to enable the 9b178fe STEP_LIMIT fallback.
func (f *Factory) LegacyMaxSteps() int { return f.legacyMaxSteps }

// SetLegacyMaxSteps overrides the legacy step cap after construction.
// Used by tests that want to exercise the STEP_LIMIT wire shape
// (TestStepLimitEmitsStepLimitCode). Production code reads the value
// once at Plugin.Apply via cordis.yml's agentLoop.legacyMaxSteps.
func (f *Factory) SetLegacyMaxSteps(n int) { f.legacyMaxSteps = n }

// CreateAgent builds a ReactLoopAgent for the prepared session.
func (f *Factory) CreateAgent(actx *cordis.Context, opts agent.CreateAgentOptions) (agent.Agent, error) {
	store, ok := cordis.GetAs[*session.Store](actx, "sessions")
	if !ok {
		return nil, fmt.Errorf("agent-loop: sessions service missing")
	}
	sess, ok := store.Get(opts.ID)
	if !ok {
		return nil, fmt.Errorf("agent-loop: session %q not prepared", opts.ID)
	}
	a := NewReactLoopAgent(actx, sess, f.llmrt, f.toolls, f.prompt, opts)
	// Install the per-agent model-selection hook so a follow-up
	// session.selectModel write (or direct settings YAML edit) is observed
	// on the next turn. Without this the routed provider/model is frozen at
	// the creation options — see 2026-09 model-switch bug. The fallback
	// chain starts with the session log's last request/header (rehydration)
	// then the creation options; the host session-controller swaps in a
	// settings-live fallback via a.Selection().SetFallback(...) once it
	// has the agentdefaultmodel service in hand (dsh installModelSelection).
	ref := agent.NewModelSelectionRef(a)
	a.selection = ref
	if _, err := agent.InstallModelSelection(actx, a, ref); err != nil {
		// Non-fatal: the agent still runs, but per-step model rerouting
		// won't take effect. Surface as a warning rather than failing
		// agent construction — preserves backward compat with code paths
		// that build agents outside the registry (tests, debug helpers).
		if actx != nil && actx.Logger() != nil {
			actx.Logger().Warn("agent-loop: installModelSelection failed",
				"agent", opts.ID, "error", err.Error())
		}
	}
	return a, nil
}

// Resume re-creates an agent for a live session (persistence lands in
// Phase 2).
func (f *Factory) Resume(actx *cordis.Context, id string) (agent.Agent, error) {
	return f.CreateAgent(actx, agent.CreateAgentOptions{ID: id})
}

// sessHasPriorRequestHeader reports whether the session log already contains
// any request/header event before the upcoming Append — i.e. whether the next
// Append is the session's first request/header. Used by runStep to pick
// `reason: "initial"` (first header ever) vs `"change"` (every later one).
func sessHasPriorRequestHeader(sess *session.Session) bool {
	for _, ev := range sess.Events() {
		if ev.Type == "request/header" {
			return true
		}
	}
	return false
}

func init() { loader.Register("agent-loop", Plugin()) }

// Plugin registers the factory on the agents service and provides the
// "agentLoop" service (dsh: agent-loop inject =
// ['agents','sessions','llm','tools','systemPrompt']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "agent-loop",
		Inject: []string{"agents", "sessions", "llm", "tools", "systemPrompt"},
		Apply: func(ctx *cordis.Context, config any) error {
			registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				return fmt.Errorf("agent-loop: agents service missing")
			}
			llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return fmt.Errorf("agent-loop: llm service missing")
			}
			toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("agent-loop: tools service missing")
			}
			prompt, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if !ok {
				return fmt.Errorf("agent-loop: systemPrompt service missing")
			}
			f := &Factory{root: ctx, llmrt: llmrt, toolls: toolls, prompt: prompt}
			cap, ok := resolveLegacyMaxSteps(config)
			if !ok {
				// Config missing or not a map: dsh parity default — no
				// built-in turn budget, runaway-turn protection is the
				// agent/turn-stopping listener's job (dsh README §"No
				// built-in turn budget"). Set `legacyMaxSteps: N>0`
				// in cordis.yml to opt into the 9b178fe STEP_LIMIT
				// fallback.
				cap = 0
			}
			if cap < 0 {
				return fmt.Errorf("agent-loop: legacyMaxSteps must be a non-negative integer (got %d)", cap)
			}
			f.legacyMaxSteps = cap
			registry.SetFactory(f)
			if err := f.installSettings(ctx); err != nil {
				return err
			}
			_, err := ctx.Provide("agentLoop", f, nil)
			return err
		},
	}
}

// resolveLegacyMaxSteps extracts the legacyMaxSteps config field. The
// cordis.yml loader hands config to Apply as map[string]any; scalars come
// back as int (yaml.v3 native) or float64 (json path) so we type-switch.
// Returns (value, true) on a present field, (0, false) on a missing
// field — the caller decides whether the missing value means
// "disabled" (dsh parity default).
func resolveLegacyMaxSteps(config any) (int, bool) {
	if config == nil {
		return 0, false
	}
	m, ok := config.(map[string]any)
	if !ok {
		return 0, false
	}
	v, ok := m["legacyMaxSteps"]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}
