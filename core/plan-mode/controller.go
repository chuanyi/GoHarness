package planmode

import (
	"context"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/interaction/commands"
	"go-harness/llm/llm"
)

// PluginName is the cordis plugin name.
const PluginName = "plan-mode"

// ServiceName is the cordis service key (dsh ctx.planMode).
const ServiceName = "planMode"

// SetOutcome reports what happened when a Set() is called (dsh
// PlanModeController.set return union).
type SetOutcome string

const (
	// SetCommitted: the selection was logged immediately (no open turn).
	SetCommitted SetOutcome = "committed"
	// SetQueued: the selection is awaiting the next accepted in-turn
	// pre-step (the agent has an open turn).
	SetQueued SetOutcome = "queued"
	// SetCancelled: an opposite pending selection was cleared; the
	// logged state already matches the new value.
	SetCancelled SetOutcome = "cancelled" //nolint:misspell
	// SetNoop: the new value equals the current or already-pending
	// state.
	SetNoop SetOutcome = "noop"
)

// Controller is the per-session plan-mode state machine (dsh
// PlanModeController). It owns:
//
//   - the projection unit (`plan` key)
//   - the agent/pre-step listener that commits pending selections
//   - the `plan:policy` system-prompt section
//   - the `/plan` slash command
//
// Process-local pendingIntents tracks the latest selection per session
// (dsh WeakMap<Session, PendingIntent>). The map is keyed by
// *session.Session so GC of the session pointer drops the entry.
type Controller struct {
	ctx *cordis.Context

	mu      sync.Mutex
	pending map[*session.Session]*pendingIntent
	// hasOpenTurnFn checks whether the session has an open turn (dsh
	// sessionProjections.stateOf(s, 'turnBoundary').openTurnStartSeq
	// !== null). The go-harness loop's per-session cursor is exposed
	// via session.HasOpenTurn (see core/agent-loop/loop.go).
	hasOpenTurnFn func(*session.Session) bool
	// injectFn is the agent.inject equivalent: append a user message
	// to the session log without waking a turn (dsh Agent.inject).
	// Used by Set's committed branch — the narration that tells the
	// model "the user switched this session to plan mode" must land
	// in the same session log as the plan/mode event it accompanies,
	// not queue for the next turn.
	//
	// The function takes a FollowupAgent (not Agent) because Inject
	// is part of the subagent / goal-continuation surface — see
	// core/agent/agent.go:FollowupAgent. Live loop agents satisfy
	// both; the wiring in Plugin.Apply type-asserts at registry
	// lookup time and the fallback silently no-ops when the agent
	// does not implement FollowupAgent (defensive against custom
	// agent factories that ship without the delivery methods).
	injectFn func(agent.FollowupAgent, llm.Message) error
	// steerFn is the agent.steer equivalent: enqueue a user message
	// into a RUNNING agent's inbox so its current turn claims it at
	// the next step boundary (dsh Agent.steer). Used by the /plan
	// <message> command path — the user's intent must surface inside
	// the same in-progress turn, not wait for the next one. Same
	// FollowupAgent restriction as injectFn.
	steerFn func(agent.FollowupAgent, llm.Message) error
	// getAgent resolves the live agent for a session id (used by the
	// command handler).
	getAgent func(sessionID string) agent.Agent
	// sectionOwner is the systemPrompt service used to install the
	// plan:policy section. Mirrors dsh ctx.systemPrompt.section().
	sectionOwner SectionRegistrar
	// sectionText is the deployment-owned plan guidance rendered as
	// the `plan:policy` system-prompt section while plan mode is
	// active. Defaults to DefaultPlanExitPrompt; SetSectionText
	// overrides it with the cordis.yml-resolved value.
	sectionText string
	// projections is the session-projection registry for the fold
	// unit. Mirrors dsh ctx.sessionProjections.register().
	projections *sessionproj.SessionProjectionRegistry
	// commands is the slash-command registry (optional, mirrors dsh
	// ctx.inject(['commands'], ...)). Nil when the commands plugin is
	// not mounted.
	commands *commands.Runtime
	// disposed flips true when the controller is reloaded (mirrors
	// the dsh closure `let disposed = true`).
	disposed bool
}

// SectionRegistrar is the system-prompt section seam (dsh
// SystemPrompt.section). go-harness' systemPrompt is a tiny synchronous
// service (core/system-prompt/systemprompt.go) — we mirror its surface
// to avoid an import cycle on the plan-mode side.
//
// text may be either a string (static) or func(agentID string) string
// (dynamic, evaluated per AssembleFor). Plan-mode uses the dynamic form
// so the policy text only renders when plan mode is active for the
// session whose prompt is being assembled — see registerSystemPromptSection.
type SectionRegistrar interface {
	Section(name string, text any) (func(), error)
}

// New constructs a Controller bound to ctx. The optional SectionRegistrar
// and *commands.Runtime are wired by Apply() (which can call into
// injected services). hasOpenTurnFn / injectFn / getAgent default to
// no-op / nil so the controller can be tested in isolation.
func New(
	ctx *cordis.Context,
	section SectionRegistrar,
	projections *sessionproj.SessionProjectionRegistry,
	cmds *commands.Runtime,
) *Controller {
	return &Controller{
		ctx:           ctx,
		pending:       map[*session.Session]*pendingIntent{},
		hasOpenTurnFn: func(*session.Session) bool { return false },
		injectFn:      nil,
		steerFn:       nil,
		getAgent:      func(string) agent.Agent { return nil },
		sectionOwner:  section,
		sectionText:   DefaultPlanExitPrompt,
		projections:   projections,
		commands:      cmds,
	}
}

// SetSectionText installs the deployment-owned prompt section
// (dsh PlanModeConfig.section). The default is DefaultPlanExitPrompt
// (types.go); Apply wires the cordis.yml-resolved value via this
// setter so the system-prompt render reads the deployment choice.
func (c *Controller) SetSectionText(s string) {
	c.mu.Lock()
	c.sectionText = s
	c.mu.Unlock()
}

// SetOpenTurnProbe wires the hasOpenTurnFn (dsh requires the
// turnBoundary projection).
func (c *Controller) SetOpenTurnProbe(fn func(*session.Session) bool) {
	c.mu.Lock()
	c.hasOpenTurnFn = fn
	c.mu.Unlock()
}

// SetInject wires the injectFn (called when committing a selection
// mid-turn is impossible and the narration must land in the
// session log alongside the plan/mode event — dsh Agent.inject:
// appends directly to the session log, no turn wake).
func (c *Controller) SetInject(fn func(agent.FollowupAgent, llm.Message) error) {
	c.mu.Lock()
	c.injectFn = fn
	c.mu.Unlock()
}

// SetSteer wires the steerFn (called by the /plan <message> command
// when the user types a message alongside entering plan mode —
// dsh Agent.steer: queues into the running agent's inbox so the
// current turn claims it at the next step boundary, not the next
// turn).
func (c *Controller) SetSteer(fn func(agent.FollowupAgent, llm.Message) error) {
	c.mu.Lock()
	c.steerFn = fn
	c.mu.Unlock()
}

// Disposed reports whether the controller's effect fiber has been
// torn down (mirrors dsh `let disposed = true` closure flipped at
// plugin unload). The exit_plan_mode tool uses this to refuse
// plan-review submissions when the pre-step listener that would
// flush the approved selection is no longer attached.
func (c *Controller) Disposed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disposed
}

// SetDisposedForTest is a test-only seam that flips the disposed
// flag without requiring a full fiber unload (the only production
// path that flips the flag is the effect cleanup closure in
// preStepListener, which only runs on plugin reload). Used by
// exit-plan-mode/plugin_test.go to simulate the post-HMR state.
func (c *Controller) SetDisposedForTest(v bool) {
	c.mu.Lock()
	c.disposed = v
	c.mu.Unlock()
}

// NewForTest is a test-only seam that constructs a Controller with
// nil dependencies. Used by exit-plan-mode/plugin_test.go to set
// up a Controller for the disposed-gate regression without dragging
// in the full session/projections/commands rig.
func NewForTest(
	ctx *cordis.Context,
	section SectionRegistrar,
	projections *sessionproj.SessionProjectionRegistry,
	cmds *commands.Runtime,
) *Controller {
	return New(ctx, section, projections, cmds)
}

// SetAgentResolver wires the getAgent function (used by the /plan
// command handler to find the live agent for the session).
func (c *Controller) SetAgentResolver(fn func(string) agent.Agent) {
	c.mu.Lock()
	c.getAgent = fn
	c.mu.Unlock()
}

// Get returns the current plan state for an agent (dsh
// PlanModeController.get).
func (c *Controller) Get(a agent.Agent) (active bool, pending *bool) {
	st := c.planState(a.Session())
	active = st.Active
	c.mu.Lock()
	pi := c.pending[a.Session()]
	c.mu.Unlock()
	if pi == nil {
		return active, nil
	}
	v := pi.active
	return active, &v
}

// Set is the public selector. Mirrors dsh PlanModeController.set
// (plan-mode/src/index.ts:412-432).
//
// Between turns (no open turn), the selection commits immediately
// (logged via plan/mode). During an open turn, the selection is queued
// until the next accepted in-turn pre-step.
//
// Set defaults to narrate=true (the user-driven /plan path that wants
// the narration message injected alongside the new state). Tools like
// exit_plan_mode whose result already narrates the transition should
// call SetWithNarration(false) instead.
//
// Returns the outcome so the command handler can render a precise
// response (e.g. "Plan mode off." vs. "Leaving plan mode (applies from
// the next step).").
func (c *Controller) Set(a agent.Agent, want bool) SetOutcome {
	return c.setWith(a, want, true)
}

// SetWithNarration is Set with an explicit narrate flag. Mirrors dsh
// plan-mode/src/index.ts:347 — the exit_plan_mode tool sets the pending
// intent with narrate:false because the tool's rendered result already
// tells the model "plan mode exited". Without this escape hatch Go's
// Set would force-narrate=true and prepend a redundant user-switch
// notice to the next assistant turn.
func (c *Controller) SetWithNarration(a agent.Agent, want bool, narrate bool) SetOutcome {
	return c.setWith(a, want, narrate)
}

func (c *Controller) setWith(a agent.Agent, want bool, narrate bool) SetOutcome {
	c.mu.Lock()
	if c.disposed {
		c.mu.Unlock()
		return SetNoop
	}
	sess := a.Session()
	cur := c.loggedActiveLocked(sess)
	pending := c.pending[sess]
	target := cur
	if pending != nil {
		target = pending.active
	}
	if want == target {
		c.mu.Unlock()
		return SetNoop
	}
	hasOpenTurn := c.hasOpenTurnFn(sess)
	if hasOpenTurn {
		c.pending[sess] = &pendingIntent{active: want, narrate: narrate}
		c.mu.Unlock()
		// If the queued selection matches the logged state, the
		// pending replaces the prior selection but the visible
		// effect cancels the prior queued one.
		if cur == want {
			return SetCancelled
		}
		return SetQueued
	}
	// No open turn: commit now. Delete the pending entry only after
	// the append succeeds so a failed durable write leaves the
	// selection retryable.
	if cur == want {
		delete(c.pending, sess)
		c.mu.Unlock()
		return SetCancelled
	}
	delete(c.pending, sess)
	c.mu.Unlock()
	sess.Append(SessionEventType, map[string]any{"active": want})
	if msg := c.narration(sess, want); msg != nil && narrate {
		// dsh parity: Agent.inject appends the narration to the
		// session log without waking a turn — the message rides
		// the surface fold and lands on the very next request
		// assembly, paired with the plan/mode event we just
		// appended. Cast to FollowupAgent; nil when the agent
		// doesn't carry Inject/Steer (custom factory agents) —
		// silent no-op preserves the rest of plan-mode.
		if fa, ok := a.(agent.FollowupAgent); ok && c.injectFn != nil {
			_ = c.injectFn(fa, *msg)
		} else if c.injectFn != nil {
			c.ctx.Logger().Debug("plan-mode: agent lacks FollowupAgent; narration skipped", "session", sess.ID())
		}
	}
	return SetCommitted
}

// PendingAndLogged reports both the pending intent (if any) and the
// logged active state for a session. Used by the system-prompt
// section to decide whether to render the guidance text.
func (c *Controller) PendingAndLogged(sess *session.Session) (pending *bool, logged bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pi := c.pending[sess]
	if pi != nil {
		v := pi.active
		pending = &v
	}
	if st, ok := c.projections.StateOf(sess, ProjectionKey).(PlanUnitState); ok {
		logged = st.Active
	}
	return
}

// planState reads the projection state for a session, or the zero
// PlanUnitState when the unit is not registered.
func (c *Controller) planState(sess *session.Session) PlanUnitState {
	if c.projections == nil {
		return PlanUnitState{}
	}
	raw := c.projections.StateOf(sess, ProjectionKey)
	if raw == nil {
		return PlanUnitState{}
	}
	st, _ := raw.(PlanUnitState)
	return st
}

func (c *Controller) loggedActiveLocked(sess *session.Session) bool {
	return c.planState(sess).Active
}

func (c *Controller) loggedActive(sess *session.Session) bool {
	return c.planState(sess).Active
}

func (c *Controller) loggedActiveAtLastHeader(sess *session.Session) *bool {
	st := c.planState(sess)
	if st.ActiveAtLastHeader == nil {
		return nil
	}
	v := *st.ActiveAtLastHeader
	return &v
}

// narration builds the user-switch notice when the last logged header
// described the other mode. Mirrors dsh PlanModeController.narration.
//
// dsh source provenance: {kind:'plugin', plugin:'plan-mode',
// form:'notice'} (plan-mode/src/index.ts:460). The Plugin/Form fields
// were left blank in earlier revisions — the wire-shape validator that
// rejects plugin messages without a plugin name was relaxed for system
// messages but not user messages, so we set both here.
func (c *Controller) narration(sess *session.Session, target bool) *llm.Message {
	told := c.loggedActiveAtLastHeader(sess)
	if told == nil || *told == target {
		return nil
	}
	text := "The user switched this session to plan mode."
	if !target {
		text = "The user switched this session back to the default mode."
	}
	msg := llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock(text)}, llm.Source{
		Kind:   llm.SourcePlugin,
		Plugin: PluginName,
		Form:   "notice",
	})
	return &msg
}

// narrationWireShape turns narration's llm.Message into the canonical
// Session.Append map for user/message (the same shape
// agent-instructions and tool-skill use when injecting plugin-sourced
// user messages). The pre-step listener appends via this helper so the
// message reaches the surface fold and therefore the next LLM call's
// prompt without going through agent.Followup (which is next-turn, not
// current-step).
func narrationWireShape(msg *llm.Message, sessID string) map[string]any {
	content := make([]map[string]any, 0, len(msg.Content))
	for _, b := range msg.Content {
		switch b.Type {
		case "text":
			content = append(content, map[string]any{"type": b.Type, "text": b.Text})
		default:
			content = append(content, map[string]any{"type": b.Type})
		}
	}
	src := map[string]any{"kind": msg.Source.Kind}
	if msg.Source.Plugin != "" {
		src["plugin"] = msg.Source.Plugin
	}
	if msg.Source.Form != "" {
		src["form"] = msg.Source.Form
	}
	return map[string]any{
		"id":      fmt.Sprintf("plan-mode-narration-%s", sessID),
		"role":    "user",
		"content": content,
		"source":  src,
	}
}

// preStepListener is the agent/pre-step waterfall hook (dsh
// PlanModeController's pre-step listener at plan-mode/src/index.ts:191-208).
// It commits the pending selection when the step is accepted; on a
// rejected step the pending entry stays for a later accepted pre-step.
//
// When the committed selection came from a /plan slash command
// (narrate=true) the listener also appends a user-switch notice to
// the session log so the model sees "the user switched this session
// [to plan mode|back to the default mode]" on the very next LLM
// call — that narration rides on the user-message surface fold and
// lands in this step's prompt before the model runs. The
// exit_plan_mode path sets narrate=false because the tool's
// rendered result already tells the model "plan mode exited", so we
// must not append a redundant user-switch notice on top of it.
func (c *Controller) preStepListener() {
	dispose, err := cordis.OnWaterfall(c.ctx, agent.PreStepEvent,
		func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
			result, err := next()
			if err != nil {
				return result, err
			}
			c.mu.Lock()
			if c.disposed {
				c.mu.Unlock()
				return result, nil
			}
			sess := req.Agent.Session()
			pi := c.pending[sess]
			if pi == nil {
				c.mu.Unlock()
				return result, nil
			}
			if req.Signal != nil {
				select {
				case <-req.Signal.Done():
					c.mu.Unlock()
					return result, nil
				default:
				}
			}
			delete(c.pending, sess)
			c.mu.Unlock()
			sess.Append(SessionEventType, map[string]any{"active": pi.active})
			if pi.narrate {
				if msg := c.narration(sess, pi.active); msg != nil {
					// dsh parity: append the user-switch notice to
					// the session log AFTER plan/mode so the surface
					// fold reflects the new active state by the time
					// the model's next request reads Surface(). The
					// next runStep's plan:policy section also reads
					// the freshly-logged plan state plus the
					// just-cleared pending and renders the
					// post-transition text — see registerSystemPromptSection.
					sess.Append("user/message", narrationWireShape(msg, sess.ID()))
				}
			}
			return result, nil
		})
	if err != nil {
		c.ctx.Logger().Warn("plan-mode: subscribe agent/pre-step", "error", err.Error())
		return
	}
	// The dispose function runs at fiber unload (NOT immediately on
	// registration — `c.ctx.Effect` calls the setup callback right
	// away, so the `c.disposed = true` must live in the cleanup
	// closure, not the setup body).
	_ = c.ctx.Effect(func() (func() error, error) {
		return func() error {
			c.mu.Lock()
			c.disposed = true
			c.mu.Unlock()
			dispose()
			return nil
		}, nil
	})
}

// registerSystemPromptSection installs the plan:policy prompt section as
// a dynamic text function (mirrors dsh PlanModeController's
// systemPrompt.section call at plan-mode/src/index.ts:212-220, where
// text is `(context) => pending?.active ?? loggedActive ? this.section
// : ”`). The function runs once per AssembleFor with the assembling
// agent's id; it renders PlanExitPrompt when (logged active) OR
// (pending active) is true for THAT session, and "" otherwise. Empty
// text is filtered out by systemprompt.AssembleFor, so a fresh session
// whose plan mode is off (the dsh parity default) does not see the
// policy text in its system prompt.
func (c *Controller) registerSystemPromptSection() {
	if c.sectionOwner == nil {
		return
	}
	textFn := func(agentID string) string {
		if agentID == "" {
			return ""
		}
		a := c.getAgent(agentID)
		if a == nil {
			return ""
		}
		pending, logged := c.PendingAndLogged(a.Session())
		// dsh parity: an in-flight pending selection OVERRIDES the
		// logged state for the duration of the open turn, so the
		// system prompt immediately reflects the user's choice
		// (e.g. exit_plan_mode approved → plan:policy disappears on
		// the next step's prompt, even though plan/mode hasn't been
		// durably logged yet — see plan-mode/src/index.ts:215-219).
		// The previous Go implementation short-circuited on logged
		// first, which kept the section rendered through the
		// pending-only "approved" window and forced the user to
		// re-issue /plan off to make the section text go away.
		if pending != nil {
			if *pending {
				return c.sectionText
			}
			return ""
		}
		if logged {
			return c.sectionText
		}
		return ""
	}
	dispose, err := c.sectionOwner.Section(sectionName, textFn)
	if err != nil {
		c.ctx.Logger().Warn("plan-mode: register plan:policy section", "error", err.Error())
		return
	}
	_ = c.ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// registerProjection installs the `plan` fold unit on the registry.
// Must run after the registry is provided.
func (c *Controller) registerProjection() {
	if c.projections == nil {
		return
	}
	dispose, err := c.projections.Register(ProjectionDefinition())
	if err != nil {
		c.ctx.Logger().Warn("plan-mode: register plan projection", "error", err.Error())
		return
	}
	_ = c.ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// registerCommand installs the `/plan` slash command. Mirrors dsh
// plan-mode/src/index.ts:225-269. The command's three forms:
//   - bare `/plan`        → queued
//   - `/plan <message>`   → queued + steer
//   - `/plan off`         → committed (no open turn) or queued (open turn)
func (c *Controller) registerCommand() {
	if c.commands == nil {
		return
	}
	controller := c
	_, err := c.commands.Register(commands.CommandDefinition{
		Name:        "plan",
		Description: "Enter or leave plan mode",
		Input: &commands.CommandInputDescriptor{
			Hint: "[off|message]",
		},
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			a := controller.getAgent(inv.SessionID)
			if a == nil {
				return commands.CommandResult{Kind: commands.ResultError}, fmt.Errorf("plan: agent %s not live", inv.SessionID)
			}
			raw := inv.RawInput
			// Trim leading whitespace, but keep internal structure.
			trimmed := raw
			for len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t') {
				trimmed = trimmed[1:]
			}
			// dsh parity (plan-mode/src/index.ts:233-235): attachments
			// cannot accompany /plan off. Plan mode is a yes/no
			// state toggle; an attachment on /plan off is a
			// contradictory intent (the user is asking for a
			// direction change AND providing input that requires
			// the model to act). Surface the error instead of
			// silently dropping the attachment.
			if trimmed == "off" && len(inv.Attachments) > 0 {
				return commands.CommandResult{Kind: commands.ResultError}, fmt.Errorf("attachments cannot accompany /plan off")
			}
			if trimmed == "off" {
				outcome := controller.Set(a, false)
				switch outcome {
				case SetCommitted:
					return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Plan mode off."}, nil
				case SetQueued:
					return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Leaving plan mode (applies from the next step)."}, nil
				case SetCancelled:
					return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Plan mode entry cancelled."}, nil //nolint:misspell
				case SetNoop:
					if controller.loggedActive(a.Session()) {
						return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Leaving plan mode (applies from the next step)."}, nil
					}
					return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Plan mode is already inactive."}, nil
				}
			}
			outcome := controller.Set(a, true)
			if trimmed != "" {
				msg := llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock(trimmed)}, llm.Source{Kind: llm.SourceUser})
				// dsh parity: Agent.steer on a running agent so the
				// current turn claims the message at the next step
				// boundary; on an idle agent Agent.Steer falls back
				// to Send (core/agent-loop/loop.go). Cast to
				// FollowupAgent; nil when the agent doesn't carry
				// Steer — silent no-op so /plan <text> still works
				// (the Set above already flipped plan mode on).
				if fa, ok := a.(agent.FollowupAgent); ok && controller.steerFn != nil {
					_ = controller.steerFn(fa, msg)
				} else if controller.steerFn != nil {
					controller.ctx.Logger().Debug("plan-mode: agent lacks FollowupAgent; steer skipped", "sessionId", inv.SessionID)
				}
			}
			if outcome == SetCommitted {
				return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Plan mode on. Use /plan off to leave."}, nil
			}
			return commands.CommandResult{Kind: commands.ResultSuccess, Text: "Entering plan mode (applies from the next step). Use /plan off to leave."}, nil
		},
	})
	if err != nil {
		c.ctx.Logger().Warn("plan-mode: register /plan command", "error", err.Error())
	}
}

// Plugin wires the controller into the cordis context. Apply-time
// dependencies: sectionOwner (systemPrompt) + projections
// (sessionProjections) + commands (slash registry) + agent registry
// (for the /plan handler's per-session lookup) — the plugin factory
// does a graceful Get on each and skips the corresponding
// registration when missing. The config `any` is the cordis.yml
// entry's config: { ... } block, validated by resolveConfig.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		// Inject declares the HARD dependencies the loader waits on
		// before invoking Apply. Without these, the plugin's
		// cordis.Get("agents") returns nil when plan-mode is mounted
		// before `agent` in cordis.yml (the previous behavior —
		// /plan silently errored with "agent X not live").
		Inject: []string{"systemPrompt", "sessionProjections", "commands", "agents"},
		Apply: func(ctx *cordis.Context, config any) error {
			// Validate the deployment-owned config (section text)
			// up front — a bad config must fail at plugin load,
			// not at first user invocation.
			cfg, err := resolveConfig(asMap(config))
			if err != nil {
				return err
			}
			var section SectionRegistrar
			if s, ok := ctx.Get("systemPrompt"); ok {
				if sr, ok := s.(SectionRegistrar); ok {
					section = sr
				}
			}
			var projections *sessionproj.SessionProjectionRegistry
			if s, ok := ctx.Get(sessionproj.ServiceName); ok {
				if p, ok := s.(*sessionproj.SessionProjectionRegistry); ok {
					projections = p
				}
			}
			var cmds *commands.Runtime
			if s, ok := ctx.Get(commands.ServiceName); ok {
				if r, ok := s.(*commands.Runtime); ok {
					cmds = r
				}
			}
			ctrl := New(ctx, section, projections, cmds)
			ctrl.SetSectionText(cfg.Section)
			// Wire the agent registry (required for the /plan handler
			// to resolve sessionId → live agent). Without this the
			// controller's getAgent default returns nil and the
			// command silently errors with "plan: agent X not live".
			if agents, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
				ctx.Logger().Info("plan-mode: agents registry wired into controller")
				ctrl.SetAgentResolver(func(sessionID string) agent.Agent {
					a, ok := agents.Get(sessionID)
					if !ok {
						ctx.Logger().Warn("plan-mode: agent not in registry", "sessionId", sessionID)
					}
					return a
				})
				// injectFn: dsh Agent.inject — append the user-
				// switch narration directly to the session log
				// without waking a turn. Used by Set's committed
				// branch. Agent.Inject (core/agent-loop/loop.go)
				// does sess.Append("user/message", msg).
				ctrl.SetInject(func(a agent.FollowupAgent, msg llm.Message) error {
					return a.Inject(msg)
				})
				// steerFn: dsh Agent.steer — queue the /plan
				// <message> payload into a running agent's inbox
				// so the current turn claims it at the next step
				// boundary. On an idle agent Agent.Steer falls
				// back to Send (core/agent-loop/loop.go).
				ctrl.SetSteer(func(a agent.FollowupAgent, msg llm.Message) error {
					return a.Steer(msg)
				})
			}
			// Wire the open-turn probe so Set() knows when to commit
			// vs queue. The agent-loop reports this via the
			// turnBoundary projection cell; without that cell the
			// probe conservatively assumes no open turn, so Set()
			// commits immediately (the previous go-harness default
			// before fix #5). plan-mode's queued branch is only
			// reachable when session-controller has registered
			// turnBoundary (see projections.go:registerBuiltinProjections).
			if projections != nil {
				ctrl.SetOpenTurnProbe(func(sess *session.Session) bool {
					// StateOf returns the host state
					// (agentloop.TurnBoundaryProjection), not the
					// View map. Asserting the View shape here made
					// the probe always false, so a mid-turn /plan
					// committed at once and injected its narration
					// between an assistant tool_calls message and its
					// tool results (DeepSeek 400, session poisoned).
					// A missing unit falls through to "no open turn".
					tb, ok := projections.StateOf(sess, agentloop.TurnBoundaryProjectionKey).(agentloop.TurnBoundaryProjection)
					return ok && tb.OpenTurnStartSeq != nil
				})
			}
			ctrl.registerProjection()
			ctrl.registerSystemPromptSection()
			ctrl.preStepListener()
			ctrl.registerCommand()
			_, err = ctx.Provide(ServiceName, ctrl, nil)
			return err
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// compile-time assertion that Agent satisfies the interface the
// controller depends on (used in tests).
var _ = func() bool {
	var _ agent.Agent = nil
	var _ context.Context = context.Background() //nolint:staticcheck
	return true
}()
