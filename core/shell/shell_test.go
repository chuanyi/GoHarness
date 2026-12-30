package shell

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gocordis/cordis"

	"go-harness/core/tools"
)

// discardLogger returns a slog.Logger that drops everything.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newShellExec returns a ShellExec for the first available shell on
// the host, with a temp-dir cwd and a permissive timeout.
func newShellExec(t *testing.T) ShellExec {
	t.Helper()
	available := DetectAvailableShells()
	if len(available) == 0 {
		t.Skip("no shells available on this host")
	}
	if runtime.GOOS != "windows" {
		// Sanity: at least one shell must resolve on PATH.
		for _, s := range available {
			if _, err := exec.LookPath(s.Name); err == nil {
				goto ok
			}
		}
		t.Skip("no shell binaries on PATH")
	}
ok:
	rt := NewLocalRuntime(t.TempDir(), discardLogger())
	rt.DefaultTimeout = 10 * time.Second
	return ShellExec{Runtime: rt, Shell: available[0], Cwd: rt.Cwd}
}

func TestRunEcho(t *testing.T) {
	se := newShellExec(t)
	argv := se.Shell.Argv("echo shell-ok")
	res, err := se.Runtime.Run(context.Background(), argv, RunOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout.Text, "shell-ok") {
		t.Fatalf("stdout = %q, want echo output", res.Stdout.Text)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0", res.ExitCode)
	}
}

func TestRunNonZeroExit(t *testing.T) {
	se := newShellExec(t)
	res, err := se.Runtime.Run(context.Background(), se.Shell.Argv("exit 7"),
		RunOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("non-zero exit must be a normal result, got err: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7", res.ExitCode)
	}
}

func TestRunTimeout(t *testing.T) {
	se := newShellExec(t)
	cmd := "sleep 10"
	if runtime.GOOS == "windows" {
		// cmd.exe 的 ping 自循环足够慢，必然撞上 1s 超时。
		cmd = "ping -n 10 127.0.0.1"
	}
	_, err := se.Runtime.Run(context.Background(), se.Shell.Argv(cmd),
		RunOptions{Timeout: 1 * time.Second, Grace: 200 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want timeout", err)
	}
}

func newTestRuntime(t *testing.T) (*cordis.Context, *tools.ToolRuntime, ShellExec) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	se := newShellExec(t)
	se.Runtime.(*LocalRuntime).DefaultTimeout = 10 * time.Second
	return ctx, rt, se
}

func escapeJSON(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// --- Phase A: env merge ---

func TestScrubEnvStripsSensitive(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin",
		"AWS_ACCESS_KEY_ID=secret",
		"MY_TOKEN=value",
		"DSH_HOME=/home",
		"NORMAL=ok",
	}
	out := ScrubEnv(parent, DefaultScrubPatterns)
	joined := strings.Join(out, "\n")
	if strings.Contains(joined, "AWS_ACCESS_KEY_ID") {
		t.Fatalf("KEY not scrubbed: %v", out)
	}
	if strings.Contains(joined, "MY_TOKEN") {
		t.Fatalf("TOKEN not scrubbed: %v", out)
	}
	if strings.Contains(joined, "DSH_HOME") {
		t.Fatalf("DSH_* not scrubbed: %v", out)
	}
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "NORMAL=ok") {
		t.Fatalf("normal entries dropped: %v", out)
	}
}

func TestMergeEnvLayerOrder(t *testing.T) {
	parent := []string{"FOO=parent", "BAR=parent", "BAZ=parent"}
	overrides := map[string]string{"NO_COLOR": "1"}
	extra := map[string]string{"FOO": "extra", "EXTRA": "v"}
	dsh := map[string]string{"FOO": "dsh", "DSH_TOKEN": "ok"}

	out := MergeEnv(parent, overrides, extra, dsh, DefaultScrubPatterns, false)
	got := make(map[string]string, len(out))
	for _, kv := range out {
		eq := strings.IndexByte(kv, '=')
		got[kv[:eq]] = kv[eq+1:]
	}
	if got["FOO"] != "dsh" {
		t.Fatalf("FOO: want dsh (highest layer wins), got %q", got["FOO"])
	}
	if got["BAR"] != "parent" || got["BAZ"] != "parent" {
		t.Fatalf("untouched parent lost: %v", got)
	}
	if got["EXTRA"] != "v" {
		t.Fatalf("EXTRA missing: %v", got)
	}
	if got["NO_COLOR"] != "1" {
		t.Fatalf("override missing: %v", got)
	}
}

func TestMergeEnvWindowsCaseInsensitive(t *testing.T) {
	parent := []string{"Path=C:\\Windows"}
	extra := map[string]string{"PATH": "C:\\Other"}
	out := MergeEnv(parent, nil, extra, nil, nil, true)
	// Path/PATH must collapse to a single entry.
	count := 0
	for _, kv := range out {
		k := kv[:strings.IndexByte(kv, '=')]
		if strings.EqualFold(k, "path") {
			count++
			// Last-write wins ⇒ "C:\Other".
			if !strings.Contains(kv, "C:\\Other") {
				t.Fatalf("PATH not overridden: %v", out)
			}
		}
	}
	if count != 1 {
		t.Fatalf("Path/PATH should collapse to one entry on Windows, got %v", out)
	}
}

func TestEnvScrubAppliedAtRuntime(t *testing.T) {
	// Inject a sensitive var into the test process env; runtime should
	// strip it before exec.
	t.Setenv("TEST_AWS_ACCESS_KEY_ID", "leaky")
	se := newShellExec(t)
	rt := se.Runtime.(*LocalRuntime)
	// Drive env via runtime internals to assert scrub.
	parent := os.Environ()
	env := MergeEnv(parent, rt.EnvOverrides, nil, nil, rt.ScrubPatterns, runtime.GOOS == "windows")
	for _, kv := range env {
		if strings.HasPrefix(kv, "TEST_AWS_ACCESS_KEY_ID=") {
			t.Fatalf("sensitive var leaked into runtime env: %s", kv)
		}
	}
}

// --- Phase A: output spill ---

func TestOutputCollectorUnderflow(t *testing.T) {
	c := NewOutputCollector(100, 1024, discardLogger())
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := c.Finalize()
	if got.Text != "hello" || got.Truncated || got.SpillPath != "" {
		t.Fatalf("underflow: %+v", got)
	}
}

func TestOutputCollectorOverflow(t *testing.T) {
	c := NewOutputCollector(10, 1024, discardLogger())
	big := strings.Repeat("x", 30)
	if _, err := c.Write([]byte(big)); err != nil {
		t.Fatal(err)
	}
	got := c.Finalize()
	if !got.Truncated {
		t.Fatalf("expected Truncated=true, got %+v", got)
	}
	if got.SpillPath == "" {
		t.Fatalf("expected spill path, got %+v", got)
	}
	if len(got.Text) != 10 {
		t.Fatalf("tail should be exactly 10 bytes, got %d", len(got.Text))
	}
	// Spill file should hold the prefix that overflowed past maxBytes.
	body, err := os.ReadFile(got.SpillPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != big {
		t.Fatalf("spill content = %q, want %q", body, big)
	}
	defer os.Remove(got.SpillPath)
}

func TestOutputCollectorSpillCap(t *testing.T) {
	// Tight spill cap: 50 bytes total. Input 100 bytes.
	c := NewOutputCollector(10, 50, discardLogger())
	if _, err := c.Write([]byte(strings.Repeat("y", 100))); err != nil {
		t.Fatal(err)
	}
	got := c.Finalize()
	if got.SpillPath == "" {
		t.Fatalf("expected spill path, got %+v", got)
	}
	body, err := os.ReadFile(got.SpillPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 50 {
		t.Fatalf("spill should be capped at 50, got %d", len(body))
	}
	defer os.Remove(got.SpillPath)
}

func TestOutputCollectorPOSIXPermission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-only")
	}
	c := NewOutputCollector(1, 64, discardLogger())
	if _, err := c.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	got := c.Finalize()
	defer os.Remove(got.SpillPath)
	st, err := os.Stat(got.SpillPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("spill perm = %o, want 0600", perm)
	}
}

// --- Phase A: render markers ---

func TestRenderResultOrder(t *testing.T) {
	r := Result{
		ExitCode: 7,
		Stdout:   CollectedOutput{Text: "out"},
		Stderr:   CollectedOutput{Text: "err"},
	}
	got := RenderResult(r)
	// stdout before stderr before exit marker.
	iOut := strings.Index(got, "out")
	iErr := strings.Index(got, "[stderr]")
	iCode := strings.Index(got, "[exit code: 7]")
	if !(iOut < iErr && iErr < iCode) { //nolint:staticcheck // QF1001 — assertion clarity
		t.Fatalf("render order wrong: stdout=%d stderr=%d exit=%d in %q",
			iOut, iErr, iCode, got)
	}
}

// TestRenderResultTimedOutKeepsExitMarkerLast: dsh renderResult reports
// the timeout (a command may trap SIGTERM and still exit) and keeps the
// signal/exit marker last, where parseExitStatus anchors.
func TestRenderResultTimedOutKeepsExitMarkerLast(t *testing.T) {
	r := Result{TimedOut: true, TimeoutMs: 1234, ExitCode: -1, Signal: "terminated"}
	got := RenderResult(r)
	if !strings.HasSuffix(got, "[timed out after 1234ms]"+nl+"[killed by signal: terminated]") {
		t.Fatalf("markers = %q", got)
	}
	if clean := RenderResult(Result{Stdout: CollectedOutput{Text: "ok" + nl}}); clean != "ok"+nl {
		t.Fatalf("exit 0 must carry no marker: %q", clean)
	}
	if empty := RenderResult(Result{ExitCode: 2}); empty != "(no output)"+nl+"[exit code: 2]" {
		t.Fatalf("empty nonzero = %q", empty)
	}
	if stopped := RenderResultStopped(Result{ExitCode: 1}, "cancelled by the user"); !strings.Contains(stopped, "[stopped: cancelled by the user]"+nl+"[exit code: 1]") { //nolint:misspell // dsh wire reason
		t.Fatalf("stopped = %q", stopped)
	}
}

func TestRenderResultSignal(t *testing.T) {
	r := Result{Signal: "terminated", ExitCode: -1}
	got := RenderResult(r)
	if !strings.Contains(got, "[killed by signal: terminated]") {
		t.Fatalf("expected signal marker, got %q", got)
	}
}

func TestRenderResultTruncatedMarker(t *testing.T) {
	r := Result{
		ExitCode: 0,
		Stdout:   CollectedOutput{Text: "tail", Truncated: true, SpillPath: "/tmp/x"},
	}
	got := RenderResult(r)
	if !strings.Contains(got, "tail") || !strings.Contains(got, "[output truncated; full output: /tmp/x]") {
		t.Fatalf("missing truncated marker: %q", got)
	}
}

// --- Phase A: kill ladder (POSIX only) ---

func TestKillTreeTerminatesGracefully(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-only graceful-kill test")
	}
	shells := DetectAvailableShells()
	bash, ok := findShell(shells, "bash")
	if !ok {
		t.Skip("bash not available")
	}
	rt := NewLocalRuntime(t.TempDir(), discardLogger())
	rt.DefaultGrace = 200 * time.Millisecond

	// sleep 30: SIGTERM should land first.
	res, err := rt.Run(context.Background(), bash.Argv("sleep 30"),
		RunOptions{Timeout: 1 * time.Second, Grace: 200 * time.Millisecond})
	if err == nil {
		t.Fatalf("expected timeout error, got nil (res=%+v)", res)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
}

// --- Phase B: shell detection + PowerShell ---

func TestDetectAvailableShellsNonEmpty(t *testing.T) {
	got := DetectAvailableShells()
	if len(got) == 0 {
		t.Fatal("expected at least one shell")
	}
	// The first entry must be runnable.
	if _, err := exec.LookPath(got[0].Name); err != nil && runtime.GOOS != "windows" {
		t.Fatalf("first detected shell %q not on PATH", got[0].Name)
	}
}

func TestResolveShellEmpty(t *testing.T) {
	got, err := ResolveShell("", DetectAvailableShells())
	if err != nil {
		t.Fatal(err)
	}
	if got.Name == "" {
		t.Fatal("ResolveShell(\"\") returned empty spec")
	}
}

func TestResolveShellUnknown(t *testing.T) {
	_, err := ResolveShell("nonexistent-shell-xyz", DetectAvailableShells())
	if err == nil {
		t.Fatal("expected error for unknown shell")
	}
}

// --- Phase B: workdir canonical ---

func TestCanonicalWorkdir(t *testing.T) {
	base := t.TempDir()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", base},
		{"absolute", filepath.Join(base, "sub"), filepath.Join(base, "sub")},
		{"relative", "sub", filepath.Join(base, "sub")},
		{"dotdot", "../x", filepath.Clean(filepath.Join(base, "..", "x"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CanonicalWorkdir(c.in, base)
			if got != c.want {
				t.Fatalf("CanonicalWorkdir(%q,%q) = %q, want %q", c.in, base, got, c.want)
			}
		})
	}
}

func findShell(in []ShellSpec, kind string) (ShellSpec, bool) {
	for _, s := range in {
		if string(s.Kind) == kind || s.Name == kind {
			return s, true
		}
	}
	return ShellSpec{}, false
}

// TestShellEncodingPrefix_CoversCmd locks the cmd.exe branch: any
// non-empty prefix returned for ShellCmd must mention chcp 65001 so
// the child cmd.exe switches to UTF-8 before running the user command.
// Without this, mojibake on Chinese Windows is guaranteed.
func TestShellEncodingPrefix_CoversCmd(t *testing.T) {
	got := ShellEncodingPrefix(ShellSpec{Kind: ShellCmd})
	if !strings.Contains(got, "chcp 65001") {
		t.Fatalf("ShellCmd prefix should set codepage to 65001 (UTF-8); got %q", got)
	}
}

// TestShellEncodingPrefix_CoversPwsh locks the pwsh branch: the
// prefix must set BOTH [Console]::OutputEncoding (ConsoleHost path)
// and $OutputEncoding (pipe path), wrapped in try/catch for
// PowerShell 5.x compatibility. Without the pipe-side setting,
// redirected stdout — exactly what os/exec captures — still emits
// OEM codepage bytes.
func TestShellEncodingPrefix_CoversPwsh(t *testing.T) {
	got := ShellEncodingPrefix(ShellSpec{Kind: ShellPwsh})
	if got == "" {
		t.Skip("pwsh prefix is platform-gated; skip on non-Windows")
	}
	for _, must := range []string{
		"[Console]::OutputEncoding",
		"$OutputEncoding",
		"UTF8",
		"try",
		"catch",
	} {
		if !strings.Contains(got, must) {
			t.Fatalf("pwsh prefix must contain %q for the pipe path to emit UTF-8; got %q", must, got)
		}
	}
}

// TestShellEncodingPrefix_EmptyForBash documents the gap: bash
// itself emits UTF-8 but bash invoking Windows PE builtins emits OEM
// codepage bytes; that case is rescued at the OutputCollector
// decode layer, not here. This test freezes the contract so future
// refactors don't silently re-introduce an empty-prefix regression.
func TestShellEncodingPrefix_EmptyForBash(t *testing.T) {
	got := ShellEncodingPrefix(ShellSpec{Kind: ShellBash})
	if got != "" {
		t.Fatalf("ShellBash prefix should be empty (rescued at decode layer, not command layer); got %q", got)
	}
}

// TestOutputCollector_GBKDecodeFallback locks the Windows OEM
// codepage fallback: when the LocalRuntime-injected decoder sees
// bytes that are NOT valid UTF-8, it must produce a string that
// round-trips through the system codepage and does NOT contain
// U+FFFD replacement characters that would mark garbled mojibake.
//
// Skipped on non-Windows and on hosts whose console codepage is
// already UTF-8 (the fallback is a no-op there and there's nothing
// to test).
func TestOutputCollector_GBKDecodeFallback(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only behavior")
	}
	dec := ConsoleDecodeFunc()
	if dec == nil {
		t.Skip("console codepage is UTF-8 or unmapped on this host; no fallback to test")
	}

	// 信=0xD0C5, 息=0xCFA2, :=0x3A, space=0x20, 测=0xB2E2, 试=0xCAD4 (all in GBK).
	gbkSample := []byte{
		0xD0, 0xC5, 0xCF, 0xA2, 0x3A, 0x20, 0xB2, 0xE2, 0xCA, 0xD4,
	}
	// Sanity: this byte sequence is NOT valid UTF-8 — must trigger the fallback.
	if utf8.Valid(gbkSample) {
		t.Fatalf("test setup error: GBK sample happens to be valid UTF-8 on this Go version")
	}

	out := dec(gbkSample)
	// Output must contain the Chinese characters, NOT replacement chars.
	if strings.ContainsRune(out, '�') {
		t.Fatalf("decode introduced replacement character (mojibake leaked through): %q", out)
	}
	for _, want := range []string{"信", "息", "测", "试"} {
		if !strings.Contains(out, want) {
			t.Fatalf("decode dropped expected char %q; output = %q", want, out)
		}
	}
}

// TestOutputCollector_UTF8Passthrough: valid UTF-8 bytes must NOT be
// re-decoded through the OEM fallback (which would corrupt them on a
// non-UTF-8 console). Output must be the bytes-as-UTF-8 string verbatim.
// This pins the "prefer UTF-8, fallback only when invalid" ordering.
func TestOutputCollector_UTF8Passthrough(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only behavior")
	}
	dec := ConsoleDecodeFunc()
	if dec == nil {
		t.Skip("no fallback installed; nothing to verify")
	}
	utf8sample := []byte("hello 你好 world") // valid UTF-8
	out := dec(utf8sample)
	if out != string(utf8sample) {
		t.Fatalf("UTF-8 passthrough changed the string: %q vs %q", out, utf8sample)
	}
}

// TestLocalRuntime_BashWhereWindowsPEBuiltin is the headline end-to-end
// test: bash invoking the Windows `where` binary with a non-existent
// pattern. On Chinese Windows this previously produced garbled
// `��Ϣ: ���ṩ��ģʽ�޷��ҵ��ļ���`; after the OEM-codepage
// fallback it must produce readable UTF-8 Chinese.
//
// Skipped on non-Windows. Skipped if bash is not the chosen shell.
func TestLocalRuntime_BashWhereWindowsPEBuiltin(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only; bash-on-Windows OEM-codepage scenario")
	}
	bash, ok := findShell(DetectAvailableShells(), "bash")
	if !ok {
		t.Skip("bash not detected on this host")
	}
	rt := NewLocalRuntime(t.TempDir(), discardLogger())
	rt.DefaultTimeout = 10 * time.Second
	if rt.Decode == nil {
		t.Skip("console codepage is UTF-8; OEM fallback not installed; nothing to verify")
	}

	argv := bash.Argv("where zstd_definitely_not_a_real_binary_xyz123")
	res, err := rt.Run(context.Background(), argv, RunOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 {
		// where.exe returns non-zero when nothing matches; if it returned
		// 0, the test premise is invalid (the binary actually exists).
		t.Skip("where.exe found a match; test premise not satisfied")
	}
	out := res.Stdout.Text
	if out == "" {
		// Some Windows builds write this to stderr instead.
		out = res.Stderr.Text
	}
	if strings.ContainsRune(out, '�') {
		t.Fatalf("garbled output reached the runtime: %q", out)
	}
	// On Chinese Windows the message is "信息: 用提供的模式无法找到文件。".
	// On other locales, `where` may write English; we only assert the
	// absence of mojibake here, plus that some non-empty text was captured.
	if out == "" {
		t.Fatalf("neither stdout nor stderr captured output for `where <missing>`")
	}
}

// nl keeps expected render strings readable.
const nl = "\n"
