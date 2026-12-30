package subagentacp

import (
	"fmt"
	"strconv"
	"strings"
)

// failureFacts enumerates the structured fields that diagnostic text may
// include. dsh parity: facts come exclusively from provider-owned
// structured data — never from the child's protocol responses, tool
// titles, or option names. The diagnostic line that reaches the model is
// built from these fields only.
type failureFacts struct {
	Stage      string
	Category   string
	StopReason string
	ExitCode   *int
	Signal     *string
}

// failureDiagnostic builds the fixed safe failure line. dsh parity:
// fields joined by "; " with the literal prefix "Subagent failure (...)"
// so the consumer (tool-subagent report layer) can match it verbatim.
func failureDiagnostic(facts failureFacts) string {
	fields := []string{
		"provider: ACP",
		fmt.Sprintf("stage: %s", facts.Stage),
		fmt.Sprintf("category: %s", facts.Category),
	}
	if facts.StopReason != "" {
		fields = append(fields, "stop reason: "+facts.StopReason)
	}
	if facts.ExitCode != nil {
		fields = append(fields, "exit code: "+strconv.Itoa(*facts.ExitCode))
	}
	if facts.Signal != nil {
		fields = append(fields, "signal: "+*facts.Signal)
	}
	return "Subagent failure (" + strings.Join(fields, "; ") + ")"
}

// permissionDecision is the structured record of one auto-answered
// permission request (dsh AcpPermissionDecision). dsh parity: only the
// policy, the request kind (after ToolKind enum normalisation), and the
// decision reach the diagnostic — never the tool title or option name.
type permissionDecision struct {
	Policy   string // "allow" | "reject"
	Kind     string // "read" | "edit" | ... | "unknown"
	Decision string // "allowed" | "denied"
}

// permissionDiagnostic builds the fixed safe permission-decision line
// (dsh permissionDiagnostic).
func permissionDiagnostic(p permissionDecision) string {
	return fmt.Sprintf("ACP unattended decision (policy: %s; request: %s; decision: %s)",
		p.Policy, p.Kind, p.Decision)
}

// diagnosticText concatenates the failure line and (if present) the
// latest permission decision line. dsh parity: failure first, permission
// second, "\n"-separated.
func diagnosticText(facts failureFacts, perm *permissionDecision) string {
	if perm == nil {
		return failureDiagnostic(facts)
	}
	return failureDiagnostic(facts) + "\n" + permissionDiagnostic(*perm)
}
