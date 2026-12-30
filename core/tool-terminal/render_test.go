package toolterminal

import (
	"strings"
	"testing"

	"go-harness/core/terminal"
)

func TestBoundTermBytesUnder(t *testing.T) {
	if got := BoundTermBytes("hi", 100); got != "hi" {
		t.Fatalf("under cap: got %q", got)
	}
}

func TestBoundTermBytesOver(t *testing.T) {
	long := strings.Repeat("x", 1024)
	got := BoundTermBytes(long, 100)
	if len(got) > 100 {
		t.Fatalf("oversize: %d", len(got))
	}
	if !strings.Contains(got, "[output truncated]") {
		t.Fatalf("missing marker: %q", got)
	}
}

func TestRenderSpawnTruncatesLongMotd(t *testing.T) {
	motd := strings.Repeat("a", 1000)
	got := RenderSpawn(RenderedSpawn{
		SessionID: "pty-1",
		Type:      "shell",
		Motd:      motd,
	}, 200)
	if len(got) > 220 {
		t.Fatalf("oversize: %d", len(got))
	}
}

func TestRenderSendExitedStatus(t *testing.T) {
	code := 0
	got := RenderSend(RenderedSend{
		Viewport:   "out",
		WaitReason: "session_exit",
		SessionStatus: struct {
			Kind     string
			ExitCode *int
			Signal   string
		}{
			Kind:     "exited",
			ExitCode: &code,
			Signal:   "",
		},
	}, 256)
	if !strings.Contains(got, "[session: exited code=0 signal=null]") {
		t.Fatalf("exited status: %q", got)
	}
}

func TestRenderListPopulated(t *testing.T) {
	pid := 99
	got := RenderList([]RenderedSessionSnapshot{
		{SessionID: "pty-1", Name: "main", Type: "shell", Status: "running", PID: &pid},
		{SessionID: "pty-2", Type: "shell", Status: "exited code=0 signal=null"},
	}, 256)
	if !strings.Contains(got, "pty-1 (main)") {
		t.Fatalf("name missing: %q", got)
	}
	if !strings.Contains(got, "pty-2") {
		t.Fatalf("second missing: %q", got)
	}
}

func TestConfigMinMaxBytes(t *testing.T) {
	cfg := resolveConfig(map[string]any{"maxResultBytes": float64(32)})
	if cfg.MaxResultBytes != DefaultMaxResultBytes {
		t.Fatalf("below minimum: got %d, want %d", cfg.MaxResultBytes, DefaultMaxResultBytes)
	}
	if cfg.EnableRunInBackground != true {
		t.Fatal("default enableRunInBackground should be true")
	}
}

func TestConfigNegativeMaxBytes(t *testing.T) {
	cfg := resolveConfig(map[string]any{"maxResultBytes": float64(-1)})
	if cfg.MaxResultBytes != DefaultMaxResultBytes {
		t.Fatalf("negative should fall back to default: got %d", cfg.MaxResultBytes)
	}
}

func TestSendSchemaBackgroundDisabled(t *testing.T) {
	schema := sendSchema(false)
	if strings.Contains(schema, "run_in_background") {
		t.Fatal("background schema should omit run_in_background when disabled")
	}
}

func TestSendSchemaBackgroundEnabled(t *testing.T) {
	schema := sendSchema(true)
	if !strings.Contains(schema, "run_in_background") {
		t.Fatal("background schema should include run_in_background when enabled")
	}
}

func TestSendBackgroundTail(t *testing.T) {
	if got := sendBackgroundTail(true); !strings.HasSuffix(got, "returns a job id for job_output/job_kill.") {
		t.Fatalf("missing background job instructions: %q", got)
	}
	if sendBackgroundTail(false) != "" {
		t.Fatal("disabled tail should be empty")
	}
}

func TestAllSignalsIsClosed(t *testing.T) {
	expected := map[terminal.TerminalSignal]bool{
		terminal.SignalSIGINT:  true,
		terminal.SignalSIGTERM: true,
		terminal.SignalSIGKILL: true,
		terminal.SignalSIGTSTP: true,
		terminal.SignalSIGHUP:  true,
	}
	if len(terminal.AllSignals) != len(expected) {
		t.Fatalf("AllSignals size: got %d", len(terminal.AllSignals))
	}
	for _, s := range terminal.AllSignals {
		if !expected[s] {
			t.Fatalf("unexpected signal: %s", s)
		}
	}
}
