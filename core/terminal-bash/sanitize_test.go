package terminalbash

import (
	"strings"
	"testing"
)

func TestSanitizerPreservesPrintable(t *testing.T) {
	s := NewSanitizer()
	got := s.Push("hello world")
	if got.Text != "hello world" {
		t.Fatalf("printable: got %q", got.Text)
	}
	if got.Prompt {
		t.Fatal("printable should not trigger prompt")
	}
}

func TestSanitizerStripsCsi(t *testing.T) {
	s := NewSanitizer()
	got := s.Push("\x1b[31mred\x1b[0m normal")
	want := "red normal"
	if got.Text != want {
		t.Fatalf("CSI strip: got %q want %q", got.Text, want)
	}
}

func TestSanitizerStripsOsc(t *testing.T) {
	s := NewSanitizer()
	got := s.Push("\x1b]0;title\x07after")
	want := "after"
	if got.Text != want {
		t.Fatalf("OSC strip: got %q want %q", got.Text, want)
	}
}

func TestSanitizerPreservesSplitEscapeAcrossChunks(t *testing.T) {
	s := NewSanitizer()
	first := s.Push("\x1b[3")
	second := s.Push("1mchopped\x1b[0m")
	combined := first.Text + second.Text
	want := "chopped"
	if combined != want {
		t.Fatalf("split escape: got %q want %q", combined, want)
	}
}

func TestSanitizerDetectsPromptMarker(t *testing.T) {
	s := NewSanitizer()
	got := s.Push("\x1b]133;D;0\x07dsh> ")
	if !got.Prompt {
		t.Fatal("expected prompt=true")
	}
	if got.PromptTail != "dsh> " {
		t.Fatalf("promptTail: got %q", got.PromptTail)
	}
}

func TestSanitizerNormalizesCRLF(t *testing.T) {
	s := NewSanitizer()
	got := s.Push("line1\r\nline2\rline3\x07")
	want := "line1\nline2\nline3"
	if got.Text != want {
		t.Fatalf("CRLF normalize: got %q want %q", got.Text, want)
	}
}

func TestBoundedBufferAppendUnderCap(t *testing.T) {
	b := NewBoundedBuffer(1024, 100)
	b.Append("hello world")
	text, _ := b.Snapshot()
	if text != "hello world" {
		t.Fatalf("under cap: got %q", text)
	}
	if b.Truncated() {
		t.Fatal("should not be truncated")
	}
}

func TestBoundedBufferDropsOnByteOverflow(t *testing.T) {
	b := NewBoundedBuffer(10, 0)
	b.Append(strings.Repeat("a", 50))
	if !b.Truncated() {
		t.Fatal("should be truncated")
	}
	text, _ := b.Snapshot()
	if len(text) > 10 {
		t.Fatalf("oversize: len=%d", len(text))
	}
}

func TestBoundedBufferRespectsLineCap(t *testing.T) {
	b := NewBoundedBuffer(1024, 2)
	b.Append("line1\nline2\nline3\n")
	text, _ := b.Snapshot()
	if !strings.Contains(text, "line3") {
		t.Fatal("most recent line should be retained")
	}
	if strings.Contains(text, "line1") {
		t.Fatal("oldest line should be evicted")
	}
}

func TestResolveConfigBashDefaults(t *testing.T) {
	r := ResolveConfig(Config{})
	if r.ShellDialect != "bash" {
		t.Fatalf("dialect: got %q", r.ShellDialect)
	}
	if r.ShellPath != "/bin/bash" {
		t.Fatalf("path: got %q", r.ShellPath)
	}
	if len(r.ShellArgs) == 0 {
		t.Fatal("bash args should default")
	}
	if r.BackendType != "shell" {
		t.Fatalf("backendType: got %q", r.BackendType)
	}
	if r.IdleSilenceMs != 3000 {
		t.Fatalf("idleSilenceMs: got %d", r.IdleSilenceMs)
	}
}

func TestResolveConfigPwshDefaults(t *testing.T) {
	r := ResolveConfig(Config{ShellDialect: "pwsh"})
	if r.ShellDialect != "pwsh" {
		t.Fatalf("dialect: got %q", r.ShellDialect)
	}
	if r.ShellPath == "" {
		t.Fatal("pwsh path should default")
	}
	if len(r.ShellArgs) == 0 {
		t.Fatal("pwsh args should default")
	}
}

func TestValidateRejectsHandoffGraceLessThanPollInterval(t *testing.T) {
	r := Resolved{Rows: 40, Cols: 160, ScrollbackMaxBytes: 4096, ScrollbackLines: 10, MaxReadBytes: 256, PollIntervalMs: 100, ExactProbeAfterMs: 150, IdleSilenceMs: 3000, HandoffGraceMs: 50, TimeoutMs: 30000, DisposeGraceMs: 3000, BackendType: "shell", ShellPath: "/bin/bash", ShellArgs: []string{"-i"}}
	if err := Validate(r); err == nil {
		t.Fatal("expected validation error for handoffGraceMs < pollIntervalMs")
	}
}

func TestValidateRejectsMaxReadBytesOverScrollback(t *testing.T) {
	r := Resolved{Rows: 40, Cols: 160, ScrollbackMaxBytes: 100, ScrollbackLines: 10, MaxReadBytes: 256, PollIntervalMs: 50, ExactProbeAfterMs: 150, IdleSilenceMs: 3000, HandoffGraceMs: 500, TimeoutMs: 30000, DisposeGraceMs: 3000, BackendType: "shell", ShellPath: "/bin/bash", ShellArgs: []string{"-i"}}
	if err := Validate(r); err == nil {
		t.Fatal("expected error for maxReadBytes > scrollbackMaxBytes")
	}
}

func TestChildEnvCommonKeys(t *testing.T) {
	env := ChildEnv("agent-1", "pty-1", "bash")
	if env["TERM"] != "dumb" {
		t.Fatalf("TERM: got %q", env["TERM"])
	}
	if env["DSH_PTY_SESSION_ID"] != "pty-1" {
		t.Fatalf("DSH_PTY_SESSION_ID: got %q", env["DSH_PTY_SESSION_ID"])
	}
	if env["DSH_SHELL"] != "1" {
		t.Fatalf("DSH_SHELL: got %q", env["DSH_SHELL"])
	}
	if env["PROMPT_COMMAND"] == "" {
		t.Fatal("PROMPT_COMMAND should be set for bash dialect")
	}
}

func TestChildEnvPwshNoColor(t *testing.T) {
	env := ChildEnv("agent-1", "pty-1", "pwsh")
	if env["NO_COLOR"] != "1" {
		t.Fatalf("NO_COLOR: got %q", env["NO_COLOR"])
	}
	if env["PROMPT_COMMAND"] != "" {
		t.Fatal("PROMPT_COMMAND should be empty for pwsh dialect")
	}
}
