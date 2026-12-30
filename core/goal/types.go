// Package goal is the Go port of @deepseek-ai/dsh-goal: the same-session
// long-running objective tracker. The durable state lives in the session
// log as `goal/change` events; the projection cell exposes the current
// goal view to clients; the activation is process-local and never
// persisted.
//
// Phase 3b-β delivers the domain + projection + replay layer. The
// driver (Phase 3b-γ), model-facing tools (Phase 3b-δ), the slash
// command (Phase 3b-δ) and the wire controller (β-3 / β-4) build on top.
//
// Design sources:
//   - dsh TS types: web-frontend/packages/goal/goal/src/types.ts
//   - dsh TS domain: web-frontend/packages/goal/goal/src/domain.ts
//   - dsh TS fold:   web-frontend/packages/goal/goal/src/fold.ts
//   - design doc:    web-frontend/docs/subsystems/goal.md
package goal

import (
	"gocordis/cordis"
)

// ProjectionKey is the session projection key written by GoalProjectionDefinition
// (dsh SessionProjectionStateMap.goal).
const ProjectionKey = "goal"

// SessionEventType is the durable event kind every accepted mutation
// appends to the session log (dsh kind: 'goal/change').
const SessionEventType = "goal/change"

// SessionEventVersion is the schema version baked into every event payload
// (dsh meta.version: 1). Fold rejects events with a different version.
const SessionEventVersion = 1

// DefaultMaxGoalRounds is the deployment default for maxGoalRounds when
// the caller omits it from CreateGoalRequest (dsh defaultMaxGoalRounds = 256).
const DefaultMaxGoalRounds = 256

// BlockedCodeRoundLimit is the stable lower-kebab-case code used when the
// driver auto-blocks a goal whose roundsStarted has caught up to its
// maxGoalRounds cap (dsh blockedAfterConsecutiveRounds semantics — the
// driver attaches this when the round budget is exhausted).
const BlockedCodeRoundLimit = "round-limit"

// GoalId is a branded id (the dsh string brand wraps the same shape —
// Go has no nominal typing for primitives so we use plain string and
// validate non-empty at the fold layer).
type GoalId string

// IsValid reports whether the id is non-empty.
func (id GoalId) IsValid() bool { return id != "" }

// GoalRef is the compare-and-set identity for one exact revision
// (dsh GoalRef).
type GoalRef struct {
	ID       GoalId `json:"id"`
	Revision int    `json:"revision"`
}

// IsValid reports whether the ref carries a real id and a positive revision.
func (r GoalRef) IsValid() bool { return r.ID.IsValid() && r.Revision > 0 }

// GoalPhase is the durable lifecycle phase (dsh GoalPhase).
type GoalPhase string

const (
	GoalPhaseActive   GoalPhase = "active"
	GoalPhasePaused   GoalPhase = "paused"
	GoalPhaseBlocked  GoalPhase = "blocked"
	GoalPhaseComplete GoalPhase = "complete"
)

// IsValid reports whether the phase is one of the four known values.
func (p GoalPhase) IsValid() bool {
	switch p {
	case GoalPhaseActive, GoalPhasePaused, GoalPhaseBlocked, GoalPhaseComplete:
		return true
	}
	return false
}

// GoalOperation is the operation kind recorded in the durable event
// (dsh GoalOperation).
type GoalOperation string

const (
	GoalOpCreate   GoalOperation = "create"
	GoalOpEdit     GoalOperation = "edit"
	GoalOpPause    GoalOperation = "pause"
	GoalOpResume   GoalOperation = "resume"
	GoalOpComplete GoalOperation = "complete"
	GoalOpBlock    GoalOperation = "block"
	GoalOpClear    GoalOperation = "clear"
)

// GoalBlockReason is the policy-owned machine-routable and human-readable
// explanation attached to a blocked phase (dsh GoalBlockReason).
type GoalBlockReason struct {
	Code    string `json:"code"`    // stable lower-kebab-case
	Message string `json:"message"` // non-empty
}

// IsValid reports whether the reason carries both halves.
func (r GoalBlockReason) IsValid() bool { return r.Code != "" && r.Message != "" }

// GoalSnapshot is the full durable state written by every non-clear
// mutation (dsh GoalSnapshot — extends GoalRef flat). The wire shape
// is flat: {id, revision, objective, phase, blockedReason?, maxGoalRounds},
// matching the dsh zod schema and the snapshotToMap encoder.
type GoalSnapshot struct {
	Ref           GoalRef
	Objective     string           `json:"objective"`
	Phase         GoalPhase        `json:"phase"`
	BlockedReason *GoalBlockReason `json:"blockedReason,omitempty"`
	MaxGoalRounds int              `json:"maxGoalRounds"`
}

// GoalActivation is the process-local continuation eligibility
// (dsh GoalActivation).
type GoalActivation string

const (
	ActivationArmed    GoalActivation = "armed"
	ActivationDisarmed GoalActivation = "disarmed"
)

// GoalView is the projection shape carrying values derived from the
// session log (dsh GoalView). Process-local activation is layered on
// top of the durable snapshot by the Runtime.
type GoalView struct {
	Snapshot      GoalSnapshot
	RoundsStarted int
	CreatedAt     int64
	UpdatedAt     int64
	Activation    GoalActivation
}

// WireView encodes the view as dsh GoalView: the GoalSnapshot fields flat
// (id, revision, objective, phase, maxGoalRounds, blockedReason?) plus
// roundsStarted, createdAt, updatedAt and activation.
func (v GoalView) WireView() map[string]any {
	out := snapshotToMap(v.Snapshot)
	out["roundsStarted"] = v.RoundsStarted
	out["createdAt"] = v.CreatedAt
	out["updatedAt"] = v.UpdatedAt
	out["activation"] = string(v.Activation)
	return out
}

// GoalProjection is the wire-shape projection cell surfaced to clients
// (dsh GoalProjection — present in the goal projection cell when a
// current goal exists).
type GoalProjection struct {
	Goal          GoalSnapshot `json:"goal"`
	RoundsStarted int          `json:"roundsStarted"`
	CreatedAt     int64        `json:"createdAt"`
	UpdatedAt     int64        `json:"updatedAt"`
}

// GoalMessageSource is the attribution the driver attaches to each
// admitted continuation-round user message (dsh GoalMessageSource).
// The goal-round-driver (Phase 3b-γ) writes Source.Kind="goal" +
// Source.Metadata={goalId, revision, round} so the agent/pre-step fence
// can identify and validate the reservation.
type GoalMessageSource struct {
	GoalID   GoalId
	Revision int
	// Round is the positive admitted continuation round (1-indexed).
	// The driver's race fence rejects messages whose Source.Round does
	// not equal goal.RoundsStarted+1 (no missed round).
	Round int
}

// GoalChangedPayload is the broadcast after a goal mutation commits
// (dsh 'goal/changed'). The driver listens to this on the agent
// subtree to redrive after every state change. The four mutator sites
// (goal-controller Service, command-goal, tool-goal, driver
// mutators) all call EmitGoalChanged on the agent's cordis context
// after they append the goal/change event to the log.
type GoalChangedPayload struct {
	SessionID string
	Operation GoalOperation
	Ref       GoalRef
	// Goal is nil for clear tombstones; populated for everything else.
	Goal *GoalView
}

// EmitGoalChanged broadcasts the change to the agent's cordis
// subtree. Pass nil to indicate "no live fiber" (the call is a no-op
// in that case — useful for tests and for driver mutators that
// already operate outside any agent context).
//
// core/goal stays agent-agnostic: callers supply the agent (or
// nil). The agent interface lives in core/agent; the import is
// safe because core/agent does NOT import core/goal.
func EmitGoalChanged(a AgentRef, payload GoalChangedPayload) {
	if a == nil {
		return
	}
	ctx := a.Ctx()
	cordis.EmitScoped(ctx, GoalChangedEvent, ctx.ScopeFilter("agents"), payload)
}

// GoalChangedEvent is the EmitScoped variable for the goal/changed
// notification. Listeners use OnWithOptions with the agent scope
// filter (Global: true is required — memory go-harness-agent-status-push).
var GoalChangedEvent = cordis.NewEmitEvent[GoalChangedPayload]("goal/changed")

// AgentRef is the minimum interface EmitGoalChanged needs from the
// host-side Agent (cordis context + scope filter). core/agent.Agent
// satisfies this naturally; the test stubs and the driver mutators
// can wrap their own types without depending on core/agent.
type AgentRef interface {
	Ctx() *cordis.Context
}

// CreateGoalRequest is the wire input for goals/create (dsh CreateGoalRequest).
// The caller may omit MaxGoalRounds; the service resolves it from
// DefaultMaxGoalRounds.
type CreateGoalRequest struct {
	Objective     string `json:"objective"`
	MaxGoalRounds int    `json:"maxGoalRounds,omitempty"`
}

// EditGoalRequest is the wire input for goals/edit (dsh EditGoalRequest).
// At least one field must be present.
type EditGoalRequest struct {
	Objective     *string `json:"objective,omitempty"`
	MaxGoalRounds *int    `json:"maxGoalRounds,omitempty"`
}

// HasAny reports whether the edit carries at least one updatable field.
func (e EditGoalRequest) HasAny() bool {
	return e.Objective != nil || e.MaxGoalRounds != nil
}

// GoalChanged is the live notification published after one durable
// mutation commits (dsh GoalChanged). Operation is the accepted op;
// Goal is nil for clear tombstones.
type GoalChanged struct {
	Operation GoalOperation
	Ref       GoalRef
	Goal      *GoalView
}

// GoalError is the typed error returned by the wire controller and
// service operations (dsh GoalError). Code is one of a closed set of
// stable lower-kebab-case strings; Message is human-readable.
type GoalError struct {
	Code    string
	Message string
	Err     error
}

// Error implements the error interface.
func (e *GoalError) Error() string {
	if e.Err != nil {
		return "goal/" + e.Code + ": " + e.Message + ": " + e.Err.Error()
	}
	return "goal/" + e.Code + ": " + e.Message
}

// Unwrap exposes the inner error so errors.Is / errors.As can traverse.
func (e *GoalError) Unwrap() error { return e.Err }

// Stable error codes for the goal wire (dsh GoalErrorCode).
const (
	GoalErrStaleRevision   = "stale-revision"
	GoalErrInvalidPhase    = "invalid-phase"
	GoalErrMissingGoal     = "missing-goal"
	GoalErrIdReuse         = "id-reuse"
	GoalErrEmptyObjective  = "empty-objective"
	GoalErrEditEmpty       = "edit-empty"
	GoalErrRoundExhausted  = "round-exhausted"
	GoalErrRoundCapInvalid = "round-cap-invalid"
	GoalErrVersionMismatch = "version-mismatch"
	GoalErrInconsistent    = "inconsistent"
	GoalErrInternal        = "internal"
)

// NewGoalError builds a typed goal error.
func NewGoalError(code, message string, err error) *GoalError {
	return &GoalError{Code: code, Message: message, Err: err}
}

// GoalProjectionState is the durable internal state held by the
// projection unit (StateVersion=6 in dsh — the projection cell evolved
// six times as the schema grew; we track the same number for forward
// compatibility with persisted cache rows).
type GoalProjectionState struct {
	// Current is the active projection or nil when no goal is current.
	Current *GoalProjection
	// SeenGoalIds is every GoalId the session has ever used, including
	// cleared tombstones (dsh asserts replay uniqueness via this set;
	// a clear does NOT free the id for reuse).
	SeenGoalIds []GoalId
	// Failure is the first replay failure encountered while folding
	// this session; subsequent failures do not overwrite it (dsh's
	// invariant — the projection cell reports the failure verbatim
	// rather than panicking the registry).
	Failure string
}

// snapshot returns a detached copy of the projection cell so view
// consumers may retain without watching for later edits (dsh doc
// contract — see subagent-model-selection/state.go).
func (s GoalProjectionState) snapshot() *GoalProjection {
	if s.Current == nil {
		return nil
	}
	out := *s.Current
	return &out
}

// sessionHeaderScopes is unused — projection Init takes session.Header
// for symmetry with other units but does not need it today (the goal
// domain has no header-derived state).
