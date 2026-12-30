package fs

import (
	"context"
	"fmt"
	"path/filepath"

	"go-harness/core/sandbox"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// Filesystem sandbox + escalation (dsh tool-fs/src/sandbox.ts over
// fs-sandbox): write/edit resolve the call's mode — the session's
// standing mode, or a strictly wider one the user approved for this one
// call — and fence the mutation: read-only denies; workspace-write denies
// targets outside the workspace; danger-full-access is unfenced. Denials
// carry the shared [sandbox: …] marker plus the escalation hint.

// CodeFsSandboxDenied is the structured sandbox denial (dsh FS_SANDBOX_DENIED).
const CodeFsSandboxDenied = "FS_SANDBOX_DENIED"

// fsSandbox is the per-plugin sandbox controller; nil fields mean the
// filesystem does not confine (no escalation fields are advertised).
type fsSandbox struct {
	// mode returns the session's standing mode.
	mode func(agentID string) string
	// approver resolves the approval channel lazily (nil = none composed).
	approver func() sandbox.Approver
}

func (s *fsSandbox) confining() bool { return s != nil && s.mode != nil }

// withEscalationFields adds sandbox_permissions + justification to a
// mutating tool's parameters (dsh FsSandboxController.schemaFields).
func withEscalationFields(params losslessjson.Value) losslessjson.Value {
	raw, _ := losslessjson.Marshal(params)
	out := losslessjson.MustUnmarshal(raw)
	props := out.(map[string]any)["properties"].(map[string]any)
	enum := make([]any, 0, len(sandbox.EscalationTargets))
	for _, m := range sandbox.EscalationTargets {
		enum = append(enum, m)
	}
	props["sandbox_permissions"] = map[string]any{
		"type": "string", "enum": enum, "description": sandbox.PermissionsDescription("operation"),
	}
	props["justification"] = map[string]any{
		"type": "string",
		"description": "Required with sandbox_permissions: one sentence for the user explaining " +
			"why this exact file operation needs the wider access. Use the language of the user’s current request.",
	}
	return out
}

// optionalString reads an optional string argument (nil when absent).
func optionalString(m map[string]any, key string) *string {
	if s, ok := m[key].(string); ok {
		return &s
	}
	return nil
}

// resolveMode is dsh FsSandboxController.resolvePolicy: validate the
// escalation pairing, then the standing mode or an approved wider one.
// ok=false means an unconfined filesystem (no mode applies).
func (s *fsSandbox) resolveMode(ctx context.Context, toolName string, m map[string]any, rc tools.RunContext) (mode string, ok bool, err error) {
	perm, why := optionalString(m, "sandbox_permissions"), optionalString(m, "justification")
	if err := sandbox.ValidateEscalationArgs(perm, why); err != nil {
		return "", false, err
	}
	if !s.confining() {
		if perm != nil {
			return "", false, fmt.Errorf("sandbox_permissions is not available in this composition (no sandboxing filesystem to escalate)")
		}
		return "", false, nil
	}
	standing := s.mode(rc.AgentID)
	if perm == nil {
		return standing, true, nil
	}
	var approver sandbox.Approver
	if s.approver != nil {
		approver = s.approver()
	}
	granted, err := sandbox.ApproveEscalation(
		sandbox.EscalationRequest{RequestedMode: *perm, Justification: *why, EffectiveMode: standing, Subject: "operation"},
		sandbox.EscalationApproval{Approver: approver, AgentID: rc.AgentID, CallID: rc.CallID, ToolName: toolName, Signal: ctx},
	)
	if err != nil {
		return "", false, err
	}
	return granted, true, nil
}

// sandboxDenied is the model-facing FS_SANDBOX_DENIED (marker + hint).
func sandboxDenied(mode string) error {
	return errFs(CodeFsSandboxDenied, sandbox.DenialMarker(mode)+"\n"+sandbox.EscalationHintMarker("operation"), nil)
}

// mutationTarget resolves a write/edit target under the call's mode and
// returns the filesystem view plus the path to hand it. An unconfined
// filesystem keeps the plain workspace containment.
func mutationTarget(call *Local, filePath, mode string, confined bool) (*Local, string, FsTarget, error) {
	target, err := call.Resolve(filePath)
	if err == nil {
		if confined && mode == sandbox.ModeReadOnly {
			return nil, "", FsTarget{}, sandboxDenied(mode)
		}
		return call, filePath, target, nil
	}
	if !confined {
		return nil, "", FsTarget{}, err
	}
	if mode != sandbox.ModeDangerFullAccess {
		return nil, "", FsTarget{}, sandboxDenied(mode)
	}
	// Unfenced: operate through a view rooted at the target's directory.
	abs := filePath
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(call.root, filePath)
	}
	abs = filepath.Clean(abs)
	return NewLocal(filepath.Dir(abs)), filepath.Base(abs), FsTarget{TargetKey: abs, DisplayPath: abs}, nil
}
