package toolralph

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	wf "go-harness/core/workflow"
)

// RalphReport is one structured round report emitted by a child.
type RalphReport struct {
	Status    string   `json:"status"` // "continue" | "complete" | "blocked"
	Summary   string   `json:"summary"`
	Evidence  []string `json:"evidence"`
	NextSteps []string `json:"nextSteps"`
	Blocker   string   `json:"blocker"`
}

// RalphTerminalResult is the script's terminal return value. The
// fields populated depend on Status:
//   - complete / blocked: Report is set
//   - budget-limited: Report is the last `continue` report
//   - round-failed: LastReport is the last successful report (or nil
//     if it failed on round 1)
type RalphTerminalResult struct {
	Status        string       `json:"status"`
	RoundsStarted int          `json:"roundsStarted"`
	Report        *RalphReport `json:"report,omitempty"`
	LastReport    *RalphReport `json:"lastReport,omitempty"`
}

// readRunResult decodes the workflow result's value (a JSON-decoded
// map from the script's terminal return) into a RalphTerminalResult,
// validating the wire shape byte-by-byte against dsh's readRunResult.
func readRunResult(value any, maxHandoffChars, _ int) (RalphTerminalResult, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
			fmt.Sprintf("ralph workflow returned a malformed terminal result (value type %T, want object)", value))
	}
	rsRaw, ok := m["roundsStarted"]
	if !ok {
		return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
			fmt.Sprintf("ralph workflow returned a malformed terminal result (missing roundsStarted; keys=%v)", sortedKeys(m)))
	}
	// roundsStarted arrives as one of:
	//   - float64:  losslessjson raw decode path (most tests)
	//   - int64:    goja Export path (production materializeResult)
	//   - int:      rare; defensive
	//   - json.Number: losslessjson parsed-via-MustUnmarshal path
	//                 (used by some test fixtures and the original
	//                 losslessjson contract this code was written
	//                 against). json.Number.String() returns the raw
	//                 lexeme; parse as float64.
	var rs float64
	switch v := rsRaw.(type) {
	case float64:
		rs = v
	case int64:
		rs = float64(v)
	case int:
		rs = float64(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				fmt.Sprintf("ralph workflow returned a malformed terminal result (roundsStarted json.Number not float-parsable: %v)", err))
		}
		rs = f
	default:
		return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
			fmt.Sprintf("ralph workflow returned a malformed terminal result (roundsStarted=%v type=%T out of [1, 1e6])", rsRaw, rsRaw))
	}
	if rs < 1 || rs > 1e6 {
		return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
			fmt.Sprintf("ralph workflow returned a malformed terminal result (roundsStarted=%v out of [1, 1e6])", rsRaw))
	}
	rounds := int(rs)
	status, _ := m["status"].(string)
	switch status {
	case "complete", "blocked":
		// Validate exact keys: report, roundsStarted, status (sorted).
		if !exactKeys(m, []string{"report", "roundsStarted", "status"}) {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				fmt.Sprintf("ralph workflow returned a malformed terminal result (status=%q, exact-keys mismatch; got=%v)", status, sortedKeys(m)))
		}
		reportRaw, _ := m["report"]
		expected := expectedStatus(status)
		rep, err := readReport(reportRaw, expected, maxHandoffChars)
		if err != nil {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult, err.Error())
		}
		return RalphTerminalResult{Status: status, RoundsStarted: rounds, Report: &rep}, nil
	case "budget-limited":
		if !exactKeys(m, []string{"report", "roundsStarted", "status"}) {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				fmt.Sprintf("ralph workflow returned a malformed terminal result (status=budget-limited, exact-keys mismatch; got=%v)", sortedKeys(m)))
		}
		if rounds < 1 {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				"ralph workflow returned budget-limited before the round limit")
		}
		rep, err := readReport(m["report"], "continue", maxHandoffChars)
		if err != nil {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult, err.Error())
		}
		return RalphTerminalResult{Status: status, RoundsStarted: rounds, Report: &rep}, nil
	case "round-failed":
		if !exactKeys(m, []string{"lastReport", "roundsStarted", "status"}) {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				fmt.Sprintf("ralph workflow returned a malformed terminal result (status=round-failed, exact-keys mismatch; got=%v)", sortedKeys(m)))
		}
		if rounds == 1 {
			if m["lastReport"] != nil {
				return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
					"ralph workflow returned an invalid first-round failure")
			}
			return RalphTerminalResult{Status: status, RoundsStarted: rounds, LastReport: nil}, nil
		}
		if m["lastReport"] == nil {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
				"ralph workflow returned a round failure without its last handoff")
		}
		rep, err := readReport(m["lastReport"], "continue", maxHandoffChars)
		if err != nil {
			return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult, err.Error())
		}
		return RalphTerminalResult{Status: status, RoundsStarted: rounds, LastReport: &rep}, nil
	default:
		return RalphTerminalResult{}, wf.NewWorkflowError(wf.ErrCodeAgentResult,
			fmt.Sprintf("ralph workflow returned an unknown terminal status %q (got keys=%v)", status, sortedKeys(m)))
	}
}

// sortedKeys returns a sorted slice of m's keys, used in error
// messages so the operator sees exactly which keys arrived.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// readReport validates one structured round report. expectedStatus
// is the status the report SHOULD carry (validated by the script's
// validateReport() before we receive it; we double-check at the
// boundary per dsh tool-ralph/src/index.ts:245-278).
func readReport(value any, expectedStatus string, maxChars int) (RalphReport, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	// Exact keys check (sorted).
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "blocker,evidence,nextSteps,status,summary" {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	status, _ := m["status"].(string)
	if status != expectedStatus {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	summary, _ := m["summary"].(string)
	if !isNormalizedText(summary) {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	evidence, ok := m["evidence"].([]any)
	if !ok || !isNormalizedList(evidence) {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	nextSteps, ok := m["nextSteps"].([]any)
	if !ok || !isNormalizedList(nextSteps) {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	blocker, ok := m["blocker"].(string)
	if !ok || blocker != trim(blocker) {
		return RalphReport{}, fmt.Errorf("ralph workflow returned a malformed round report")
	}
	rep := RalphReport{
		Status: status, Summary: summary,
		Evidence:  toStringSlice(evidence),
		NextSteps: toStringSlice(nextSteps),
		Blocker:   blocker,
	}
	// Per-status field rules (dsh parity).
	switch status {
	case "continue":
		if len(rep.NextSteps) == 0 || rep.Blocker != "" {
			return RalphReport{}, fmt.Errorf("ralph workflow returned an invalid continuing report")
		}
	case "complete":
		if len(rep.Evidence) == 0 || len(rep.NextSteps) != 0 || rep.Blocker != "" {
			return RalphReport{}, fmt.Errorf("ralph workflow returned an invalid completion report")
		}
	case "blocked":
		if !isNormalizedText(rep.Blocker) {
			return RalphReport{}, fmt.Errorf("ralph workflow returned an invalid blocked report")
		}
	}
	// Serialization size cap.
	raw, _ := json.Marshal(rep)
	if len(raw) > maxChars {
		return RalphReport{}, fmt.Errorf("ralph workflow returned an oversized handoff (%d > %d)", len(raw), maxChars)
	}
	return rep, nil
}

// exactKeys returns true iff m's key set matches want exactly.
func exactKeys(m map[string]any, want []string) bool {
	if len(m) != len(want) {
		return false
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	for i, k := range want {
		if got[i] != k {
			return false
		}
	}
	return true
}

func isNormalizedText(s string) bool {
	return len(s) > 0 && s == trim(s)
}

func isNormalizedList(arr []any) bool {
	for _, v := range arr {
		s, ok := v.(string)
		if !ok || !isNormalizedText(s) {
			return false
		}
	}
	return true
}

func trim(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

func toStringSlice(arr []any) []string {
	out := make([]string, len(arr))
	for i, v := range arr {
		out[i], _ = v.(string)
	}
	return out
}

func expectedStatus(status string) string {
	switch status {
	case "complete":
		return "complete"
	case "blocked":
		return "blocked"
	}
	return "continue"
}
