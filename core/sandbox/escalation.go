package sandbox

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Escalation vocabulary shared by every sandbox-enforcing tool family
// (dsh dsh-sandbox/escalation.ts): the strictly-wider ladder, the argument
// pairing, the model-facing markers, and ApproveEscalation — the ordered
// fail-closed sequence that resolves a sandbox_permissions request through
// the approval channel before anything executes. One home keeps bash and
// the filesystem tools' ordering and texts from drifting apart.

// Sandbox modes.
const (
	ModeReadOnly         = "read-only"
	ModeWorkspaceWrite   = "workspace-write"
	ModeDangerFullAccess = "danger-full-access"
)

// WiderModes is what a call whose effective mode is the key may escalate
// to (checked at execution, never baked into a schema).
var WiderModes = map[string][]string{
	ModeReadOnly:       {ModeWorkspaceWrite, ModeDangerFullAccess},
	ModeWorkspaceWrite: {ModeDangerFullAccess},
}

// EscalationTargets is the closed target vocabulary advertised whenever the
// mounted capability confines.
var EscalationTargets = []string{ModeWorkspaceWrite, ModeDangerFullAccess}

// ValidateEscalationArgs checks the pairing a schema cannot express:
// sandbox_permissions and justification travel together, and the
// justification is a non-empty sentence. Nil means "argument absent".
func ValidateEscalationArgs(sandboxPermissions, justification *string) error {
	if sandboxPermissions != nil && justification == nil {
		return fmt.Errorf("invalid escalation: sandbox_permissions requires a justification")
	}
	if justification != nil && sandboxPermissions == nil {
		return fmt.Errorf("invalid escalation: justification is only valid together with sandbox_permissions")
	}
	if justification != nil && strings.TrimSpace(*justification) == "" {
		return fmt.Errorf("invalid justification: expected a non-empty sentence")
	}
	return nil
}

// DenialMarker is the model-facing policy-denial line.
func DenialMarker(mode string) string {
	return fmt.Sprintf("[sandbox: file access denied under %s mode]", mode)
}

// EscalationHintMarker is the same-turn hint that rides a denial when the
// composition advertises the escalation fields. subject is "command" for
// shells, "operation" for filesystem mutations.
func EscalationHintMarker(subject string) string {
	return fmt.Sprintf("[sandbox: escalation available — retry this exact %s once with sandbox_permissions (the narrowest wider mode that suffices) + justification; the approval prompt asks the user]", subject)
}

// PermissionsDescription is the model-facing sandbox_permissions
// parameter description.
func PermissionsDescription(subject string) string {
	return fmt.Sprintf("The narrowest wider sandbox mode for a one-shot retry of the exact %s the sandbox just denied; the retry asks the user for approval.", subject)
}

// Escalation outcomes (structurally the approval seam's outcomes).
const (
	OutcomeAllowedOnce = "allowed-once"
	OutcomeRejected    = "rejected"
	OutcomeCancelled   = "cancelled" //nolint:misspell // dsh wire vocabulary
	OutcomeUnavailable = "unavailable"
)

// ApprovalAsk is one escalation question put to the approval channel.
type ApprovalAsk struct {
	AgentID       string
	ToolName      string
	CallID        string
	Reason        string
	DisplayReason map[string]string
	Signal        context.Context
}

// Approver is the minimal approval channel ApproveEscalation needs (the
// tool layer adapts ctx.approval to it, so this package imports no
// approval code). Nil means no approval service is composed.
type Approver func(ask ApprovalAsk) string

// EscalationRequest is one escalation as ApproveEscalation judges it.
type EscalationRequest struct {
	RequestedMode string
	Justification string
	// EffectiveMode is the call's standing mode; repeating it needs no
	// approval.
	EffectiveMode string
	// Subject is the family's noun ("command" / "operation").
	Subject string
}

// EscalationApproval carries the approval ingredients the tool holds.
type EscalationApproval struct {
	Approver Approver
	// AgentID is the calling agent; "" fails closed.
	AgentID  string
	CallID   string
	ToolName string
	Signal   context.Context
}

// ApproveEscalation resolves a sandbox permission request before execution
// (dsh approveEscalation): repeating the effective mode returns it; a
// strictly wider mode requires approval and applies only to this call;
// everything else fails before execution with the dsh texts.
func ApproveEscalation(req EscalationRequest, approval EscalationApproval) (string, error) {
	mode := req.RequestedMode
	if mode == req.EffectiveMode {
		return req.EffectiveMode, nil
	}
	if !slices.Contains(WiderModes[req.EffectiveMode], mode) {
		return "", fmt.Errorf("sandbox escalation to %q is not strictly wider than this call's current %q mode", mode, req.EffectiveMode)
	}
	if approval.Approver == nil {
		return "", fmt.Errorf("sandbox escalation to %q requires approval, but no approval service is composed", mode)
	}
	if approval.AgentID == "" {
		return "", fmt.Errorf("sandbox escalation to %q requires approval, but the call has no agent to route it through", mode)
	}
	outcome := approval.Approver(ApprovalAsk{
		AgentID:  approval.AgentID,
		ToolName: approval.ToolName,
		CallID:   approval.CallID,
		// Self-contained for the audit trail: the target mode is part of
		// the grant's identity.
		Reason: fmt.Sprintf("escalate sandbox to %s: %s", mode, req.Justification),
		DisplayReason: map[string]string{
			"en": fmt.Sprintf("Allow this operation with %s permissions: %s", mode, req.Justification),
			"zh": fmt.Sprintf("允许本次操作使用 %s 权限：%s", mode, req.Justification),
		},
		Signal: approval.Signal,
	})
	switch outcome {
	case OutcomeAllowedOnce:
		return mode, nil
	case OutcomeRejected:
		return "", fmt.Errorf("the user rejected escalating this %s to %q; it stays denied, so stop and explain instead of working around it", req.Subject, mode)
	case OutcomeCancelled:
		return "", fmt.Errorf("approval for escalating to %q was cancelled", mode) //nolint:misspell // dsh text
	default:
		return "", fmt.Errorf("sandbox escalation to %q requires approval, but no approval channel is available", mode)
	}
}

// EscalationAsker is implemented by the approval service (ctx "approval"):
// tools resolve it through the context and adapt it with ApproverOf, so
// core packages never import the approval package.
type EscalationAsker interface {
	AskEscalation(ask ApprovalAsk) string
}

// ApproverOf adapts an EscalationAsker; nil stays nil (no approval service).
func ApproverOf(a EscalationAsker) Approver {
	if a == nil {
		return nil
	}
	return a.AskEscalation
}
