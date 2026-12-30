// Package planmode is the Go port of @deepseek-ai/dsh-plan-mode: per-session
// logged plan mode that injects a deployment-owned `plan:policy` prompt
// section when active, plus the `/plan` slash command and a stable
// `exit_plan_mode` tool (registered in interaction/exit-plan-mode).
//
// Architecture (mirrors dsh):
//
//	layer  data        session-log `plan/mode` event + projection fold
//	layer  control     PlanModeController service + /plan command + exit tool
//	layer  ui          PlanModeControl chip + PlanReviewPanel (frontend only)
//
// The controller listens on agent/pre-step; the listener appends the
// pending `plan/mode` selection inside an open turn (no Session.append
// re-entrancy because pre-step is outside the session-log publication).
// A failed append is retryable on the next accepted pre-step; the seam
// is the same one the goal-round-driver uses.
package planmode

// ProjectionKey is the session projection key written by
// ProjectionDefinition (dsh SessionProjectionStateMap.plan).
const ProjectionKey = "plan"

// SessionEventType is the durable event kind every accepted mode change
// appends to the session log (dsh kind: 'plan/mode').
const SessionEventType = "plan/mode"

// ExitPlanModeToolName is the model-facing tool name (dsh EXIT_PLAN_MODE).
// Stays registered while plan mode is inactive so the request tool
// catalog is stable across transitions.
const ExitPlanModeToolName = "exit_plan_mode"

// PlanReviewID is the review question's id, echoed in the answer.
const PlanReviewID = "plan-review"

// ApproveLabel is the review question's approve option label.
const ApproveLabel = "Approve"

// KeepPlanningLabel is the review question's keep-planning option label.
const KeepPlanningLabel = "Keep planning"

// DefaultPlanExitPrompt is the dsh PlanModeConfig.section default
// (packages/plan/plan-mode/src/index.ts:78). Plan-mode is dead
// without a deployment-owned prompt section — the model has no
// guidance on what NOT to do, and the wire shape of plan mode
// silently degrades to "ignore the user's plan-mode request."
//
// Deployments that need different guidance supply it via the
// cordis.yml entry's config: { section: ... } block; see
// config.go:resolveConfig.
const DefaultPlanExitPrompt = "Plan mode is active. You MUST NOT make any edits, run any non-readonly tools " +
	"(including changing configs or making commits), or otherwise make any changes to the system. " +
	"This includes installing or updating packages, running builds, and other stateful actions. " +
	"You may still answer questions, read files, and run read-only tools. " +
	"You should use the `exit_plan_mode` tool when you are ready to present your plan " +
	"to the user for approval. " +
	"While in plan mode, you should focus on understanding the user's request and " +
	"producing a clear, complete plan. Do not stop to ask the user clarifying questions; " +
	"make reasonable assumptions and document them in the plan instead."

// PlanExitPrompt is the legacy alias kept for callers / tests that
// referenced the constant before the deployment-config refactor.
// New code should use the per-Controller Section() resolved from
// config.go:resolveConfig.
const PlanExitPrompt = DefaultPlanExitPrompt

// PlanProjection is the wire-shape projection cell surfaced to clients
// (dsh PlanProjection — present in the `plan` projection key when the
// unit is registered).
type PlanProjection struct {
	// Active is the logged plan mode (the last `plan/mode`, inactive
	// before the first).
	Active bool `json:"active"`
	// Pending is true while a logged /plan selection targets a state
	// other than active, has not failed through its paired
	// command/done, and no later `plan/mode` event has recorded that
	// state.
	Pending bool `json:"pending"`
}

// PlanUnitState is the host fold state (dsh PlanUnitState). Held by
// the projection unit's `State` cell; never directly exposed to
// clients (the View function derives PlanProjection from it).
type PlanUnitState struct {
	// Active is the logged plan mode.
	Active bool
	// Wanted is the selection's target mode; nil when no selection is
	// outstanding.
	Wanted *bool
	// Running is the latest /plan command awaiting its paired
	// command/done.
	Running *PlanRunning
	// ActiveAtLastHeader is the active state recorded by the latest
	// request/header, or nil.
	ActiveAtLastHeader *bool
}

// PlanRunning is the running plan command identity.
type PlanRunning struct {
	CommandID string
	Wanted    bool
}

// pendingIntents is the per-session selection queue (the controller's
// process-local equivalent of dsh's WeakMap<Session, PendingIntent>).
// Keyed by *session.Session; nil when no selection is outstanding.
type pendingIntent struct {
	active  bool
	narrate bool
}

// SectionOrder is the dsh PLAN_POLICY system-prompt section order. We
// hardcode it here (dsh ctx.systemPrompt.getSectionOrder('PLAN_POLICY')
// returns the same number).
const SectionOrder = 50

// sectionName is the system-prompt section tag (dsh name 'plan:policy').
const sectionName = "plan:policy"
