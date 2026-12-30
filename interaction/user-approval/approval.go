// Package approval is the Go port of @deepseek-ai/dsh-user-approval: the
// ctx service "approval" that gates tools marked RequiresApproval.
//
// Semantics (dsh contract):
//   - per-session policy "ask" | "never", persisted as the durable
//     approval/policy session event;
//   - policy "never" denies every request (no user interaction);
//   - policy "ask" consults the installed decider; without a decider
//     (headless) the request fails closed as "unavailable";
//   - "allowed-once" is the only grant; "canceled" / "unavailable" deny;
//   - every actual ask records the durable audit pair approval/asked +
//     approval/decided in the session log.
//
// Go adaptation (§3.1 of docs/migration.md): the gate runs through the tools
// ApprovalHook — outside the scheduler lock, so the decider may block on
// user input (dsh runs the equivalent through the async tools/pre-execute
// waterfall).
package approval

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox"
	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// Policy is one per-session approval policy.
type Policy = string

// Policies (dsh ApprovalPolicy).
const (
	PolicyAsk   = "ask"
	PolicyNever = "never"
)

// Outcome is one approval decision.
type Outcome = string

// Outcomes (dsh ApprovalOutcome).
const (
	OutcomeAllowedOnce = "allowed-once"
	OutcomeRejected    = "rejected"
	OutcomeCancelled   = "cancelled" //nolint:misspell
	OutcomeUnavailable = "unavailable"
)

// NormalizeOutcome maps a non-vocabulary answer to the fail-closed
// "unavailable" (dsh OUTCOMES normalization).
func NormalizeOutcome(o string) Outcome {
	switch o {
	case OutcomeAllowedOnce, OutcomeRejected, OutcomeCancelled, OutcomeUnavailable:
		return o
	}
	return OutcomeUnavailable
}

// Request is one approval ask (dsh ApprovalRequest subset).
type Request struct {
	AgentID  string
	ToolName string
	// CallID is the exact tool call being decided, when known.
	CallID string
	// Reason is the asker's human-readable explanation (audited).
	Reason string
	// DisplayReason is localized presentation only (never audited), keyed
	// by locale with "en" required when set.
	DisplayReason map[string]string
	Arguments     losslessjson.Value
	// Signal is the caller's cancellation; blocking deciders must observe
	// it (stdin readers cannot, and are documented as such).
	Signal context.Context
}

// Decider resolves one ask; it may block (runs in the turn goroutine, not
// under the scheduler lock).
type Decider func(req Request) Outcome

// Service is the ctx service "approval" (dsh ApprovalService).
type Service struct {
	ctx *cordis.Context
	ss  *session.Store // sessions store for policy lookup + audit

	mu      sync.Mutex
	decider Decider
	sandbox SandboxPolicy
}

// SandboxPolicy is the sandbox-mode seam the approval gate consults (dsh:
// the approval ask originates in the sandbox policy layer — full access
// never asks, read-only never asks; only the workspace-write band consults
// the approval policy).
type SandboxPolicy interface {
	ModeFor(agentID string) string
}

// New creates the service.
func New(ctx *cordis.Context, ss *session.Store) *Service {
	return &Service{ctx: ctx, ss: ss}
}

// SetDecider installs the interactive decider (chat mode); nil means
// headless (asks fail closed as unavailable).
func (s *Service) SetDecider(d Decider) {
	s.mu.Lock()
	s.decider = d
	s.mu.Unlock()
}

// SetSandboxPolicy installs the sandbox-mode seam (wired by the
// permission-presets service, which owns the mode+policy bundle).
func (s *Service) SetSandboxPolicy(p SandboxPolicy) {
	s.mu.Lock()
	s.sandbox = p
	s.mu.Unlock()
}

// PolicyFor resolves the effective policy: the latest approval/policy event
// in the session log, else "ask" (dsh effective policy projection).
func (s *Service) PolicyFor(agentID string) Policy {
	sess, ok := s.ss.Get(agentID)
	if !ok {
		return PolicyAsk
	}
	policy := PolicyAsk
	for _, ev := range sess.Events() {
		if ev.Type != "approval/policy" {
			continue
		}
		var p struct {
			Policy string `json:"policy"`
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil || json.Unmarshal(raw, &p) != nil {
			continue
		}
		if p.Policy == PolicyNever || p.Policy == PolicyAsk {
			policy = p.Policy
		}
	}
	return policy
}

// SetPolicy records the durable approval/policy event for the session
// (dsh ApprovalService.setPolicy).
func (s *Service) SetPolicy(agentID string, policy Policy) error {
	if policy != PolicyAsk && policy != PolicyNever {
		return fmt.Errorf("approval: unknown policy %q", policy)
	}
	sess, ok := s.ss.Get(agentID)
	if !ok {
		return fmt.Errorf("approval: session %q not found", agentID)
	}
	sess.Append("approval/policy", map[string]any{"policy": policy})
	return nil
}

// ToolGate is the tools ApprovalHook: resolve policy, consult the decider,
// audit the outcome (dsh approval.request + the pre-execute deny path).
func (s *Service) ToolGate(input tools.ExecutionInput, def *tools.ToolDefinition) (bool, string, error) {
	// 沙箱模式是审批的先决层（dsh 的审批请求源自沙箱策略层）：
	//   - danger-full-access：预设本身即预授权，永不发起审批；
	//   - read-only：不弹审批框，由工具自身的模式门禁给出具体拒绝；
	//   - workspace-write：唯一走审批策略（ask → 询问；never → 自动拒绝）。
	if s.sandbox != nil {
		switch s.sandbox.ModeFor(input.AgentID) {
		case "danger-full-access":
			return true, "", nil
		case "read-only":
			return true, "", nil
		}
		// A strictly wider sandbox escalation is asked by the tool itself
		// (with the model's justification) before anything runs; asking
		// here too would put two prompts on one call.
		if escalates(input.Arguments, s.sandbox.ModeFor(input.AgentID)) {
			return true, "", nil
		}
	}
	outcome := s.Request(Request{
		AgentID: input.AgentID, ToolName: input.Name, CallID: input.CallID,
		Arguments: input.Arguments, Signal: input.Signal,
	})
	switch outcome {
	case OutcomeAllowedOnce:
		return true, "", nil
	case OutcomeRejected:
		if s.PolicyFor(input.AgentID) == PolicyNever {
			return false, "approval policy: never", nil
		}
		return false, "approval rejected", nil
	case OutcomeCancelled:
		return false, "approval canceled", nil
	default:
		return false, "approval unavailable (headless: no browser connected)", nil
	}
}

// Request asks the answerer chain for one decision (dsh
// ApprovalService.request): an aborted signal is canceled, policy
// "never" is "rejected" without asking, a missing decider is
// "unavailable" (fail closed). Every call writes the approval/asked +
// approval/decided audit pair. Unlike ToolGate it does not consult the
// sandbox band: a sandbox escalation always asks.
func (s *Service) Request(req Request) Outcome {
	outcome, _ := s.RequestWithID(req)
	return outcome
}

// RequestWithID returns the audit correlation ID, never a reusable grant.
func (s *Service) RequestWithID(req Request) (Outcome, string) {
	id := "appr-" + rand.Text()
	sess, _ := s.ss.Get(req.AgentID)
	auditAsked(sess, req, id)
	outcome := s.decide(req)
	if req.Signal != nil && req.Signal.Err() != nil {
		outcome = OutcomeCancelled
	}
	if sess != nil {
		sess.Append("approval/decided", map[string]any{"id": id, "outcome": outcome})
	}
	return outcome, id
}

func (s *Service) decide(req Request) Outcome {
	if req.Signal != nil && req.Signal.Err() != nil {
		return OutcomeCancelled
	}
	if s.PolicyFor(req.AgentID) == PolicyNever {
		return OutcomeRejected
	}
	s.mu.Lock()
	decider := s.decider
	s.mu.Unlock()
	if decider == nil {
		return OutcomeUnavailable
	}
	return NormalizeOutcome(decider(req))
}

// escalates reports a call that requests a strictly wider sandbox mode
// with a non-blank justification.
func escalates(args losslessjson.Value, mode string) bool {
	m, _ := args.(map[string]any)
	target, _ := m["sandbox_permissions"].(string)
	why, _ := m["justification"].(string)
	return strings.TrimSpace(why) != "" && slices.Contains(sandbox.WiderModes[mode], target)
}

// AskEscalation implements sandbox.EscalationAsker: one sandbox escalation
// question through Request (always asked, whatever the sandbox band).
func (s *Service) AskEscalation(ask sandbox.ApprovalAsk) string {
	return s.Request(Request{
		AgentID: ask.AgentID, ToolName: ask.ToolName, CallID: ask.CallID,
		Reason: ask.Reason, DisplayReason: ask.DisplayReason, Signal: ask.Signal,
	})
}

var _ sandbox.EscalationAsker = (*Service)(nil)

// auditAsked and Request write the durable approval/asked +
// approval/decided pair (dsh audit contract: {id, toolName, callId?,
// reason?} then {id, outcome}; displayReason is never persisted).
func auditAsked(sess *session.Session, req Request, id string) {
	if sess == nil {
		return
	}
	data := map[string]any{"id": id, "toolName": req.ToolName}
	if req.CallID != "" {
		data["callId"] = req.CallID
	}
	if req.Reason != "" {
		data["reason"] = req.Reason
	}
	if req.ToolName == "permission_preset" {
		args, _ := req.Arguments.(map[string]any)
		data["preset"] = args["preset"]
	}
	sess.Append("approval/asked", data)
}

func init() { loader.Register("user-approval", Plugin()) }

// Plugin provides the approval service and installs the tools gate (dsh:
// user-approval inject = ['shell','approval','sessions'] subset — the
// shell/policy consumers arrive in Phase 2c).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "user-approval",
		Inject: []string{"sessions", "tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			ss, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("user-approval: sessions service missing")
			}
			toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("user-approval: tools service missing")
			}
			svc := New(ctx, ss)
			toolls.SetApprovalHook(svc.ToolGate)
			_, err := ctx.Provide("approval", svc, nil)
			return err
		},
	}
}
