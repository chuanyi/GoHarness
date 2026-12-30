package terminal

import (
	"encoding/json"
	"testing"
)

// TestTerminalSessionStatusJSONTags pins the wire-shape bug found
// 2026-09-25: TerminalSessionStatus had no json tags, so
// encoding/json emitted "Kind"/"ExitCode"/"Signal" (the capitalized Go
// field names) instead of the lowercase keys core/tool-terminal's
// Render functions read back out of the re-parsed map[string]any
// (terminal_send and terminal_list both do `s["kind"]`,
// `s["exitCode"]`, `s["signal"]` — see plugin.go). Every terminal_send
// result therefore reported "exited code=null signal=null" for ANY
// session, running or not — Kind never round-tripped as "running"
// because the key it was looked up under was never the key it was
// written under.
func TestTerminalSessionStatusJSONTags(t *testing.T) {
	code := 7
	status := ExitedStatus(&code, "SIGTERM")
	b, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["kind"] != "exited" {
		t.Errorf(`m["kind"] = %v, want "exited" (raw JSON: %s)`, m["kind"], b)
	}
	if m["signal"] != "SIGTERM" {
		t.Errorf(`m["signal"] = %v, want "SIGTERM"`, m["signal"])
	}
	if ec, ok := m["exitCode"].(float64); !ok || int(ec) != 7 {
		t.Errorf(`m["exitCode"] = %v, want 7`, m["exitCode"])
	}

	running := RunningStatus()
	b2, err := json.Marshal(running)
	if err != nil {
		t.Fatalf("marshal running: %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(b2, &m2); err != nil {
		t.Fatalf("unmarshal running: %v", err)
	}
	if m2["kind"] != "running" {
		t.Errorf(`running status: m["kind"] = %v, want "running" (raw JSON: %s)`, m2["kind"], b2)
	}
}
