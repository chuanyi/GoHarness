// tui-e2e drives the real `go-harness tui` binary inside a pseudo console
// (ConPTY on Windows) and asserts on the rebuilt screen — the TUI's
// real-terminal smoke test (docs/tui.md §3). The plugin tree is the
// shipped cordis.yml (via include), patched to the offline mock model.
//
// Run: go run ./cmd/tui-e2e [-scenario name] [-v] [-bin prebuilt.exe]
//
// Each scenario prints PASS/FAIL; exit 1 on the first failure. Opt-in
// scenarios (long-running measurements such as "long") only run when
// named with -scenario.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	gopty "github.com/aymanbagabas/go-pty"
)

var (
	verbose  = flag.Bool("v", false, "print the screen after each scenario")
	keep     = flag.Bool("keep", false, "keep the work dir (binary, config, homes with logs/tui.log)")
	prebuilt = flag.String("bin", "", "run this go-harness binary instead of building ./cmd/go-harness (e.g. an older build to compare)")
)

func main() {
	only := flag.String("scenario", "", "run one scenario by name")
	flag.Parse()

	root, err := repoRoot()
	if err != nil {
		fail("locate repo: %v", err)
	}
	work, err := os.MkdirTemp("", "tui-e2e-")
	if err != nil {
		fail("tempdir: %v", err)
	}
	if *keep {
		fmt.Println("work dir:", work)
	} else {
		defer func() { _ = os.RemoveAll(work) }()
	}
	bin := filepath.Join(work, "go-harness.exe")
	if *prebuilt != "" {
		if bin, err = filepath.Abs(*prebuilt); err != nil {
			fail("bin: %v", err)
		}
	} else {
		build := exec.Command("go", "build", "-o", bin, "./cmd/go-harness")
		build.Dir = root
		build.Stdout, build.Stderr = os.Stdout, os.Stderr
		if err := build.Run(); err != nil {
			fail("build: %v", err)
		}
	}
	cfg, err := writeConfig(root, work)
	if err != nil {
		fail("config: %v", err)
	}

	env := harnessEnv{bin: bin, cfg: cfg, root: root, work: work}
	for _, sc := range scenarios {
		if *only != "" && sc.name != *only || *only == "" && optIn[sc.name] {
			continue
		}
		start := time.Now()
		if err := sc.run(env); err != nil {
			fmt.Printf("FAIL %s (%s): %v\n", sc.name, time.Since(start).Round(time.Millisecond), err)
			os.Exit(1)
		}
		fmt.Printf("PASS %s (%s)\n", sc.name, time.Since(start).Round(time.Millisecond))
	}
}

func fail(format string, args ...any) {
	fmt.Printf("FAIL setup: "+format+"\n", args...)
	os.Exit(1)
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "cordis.tui.yml")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("cordis.tui.yml not found above cwd")
		}
		dir = parent
	}
}

// writeConfig copies cordis.yml next to a mock-patched TUI config.
func writeConfig(root, work string) (string, error) {
	base, err := os.ReadFile(filepath.Join(root, "cordis.yml"))
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, "cordis.yml"), base, 0o644); err != nil {
		return "", err
	}
	path := filepath.Join(work, "cordis.tui.yml")
	return path, os.WriteFile(path, []byte(mockPatchedConfig), 0o644)
}

// mockPatchedConfig is the shipped tree (via include) on the offline mock
// model, without MCP subprocesses or the web front-end.
const mockPatchedConfig = `
- id: base
  include: cordis.yml
  patches:
    - id: webserver
      config: {host: 127.0.0.1, port: 0}
    - id: frontend-static
      disabled: true
    - id: mcp-minimax
      disabled: true
    - id: agent-default-model
      config: {provider: mock, model: mock-1}
- id: tui
  name: tui
`

type harnessEnv struct {
	bin, cfg, root, work string
}

// session is one running TUI process.
type session struct {
	pty  gopty.Pty
	cmd  *gopty.Cmd
	scr  *screen
	done chan error
	home string
}

func (e harnessEnv) start(home string, cols, rows int, args ...string) (*session, error) {
	pty, err := gopty.New()
	if err != nil {
		return nil, err
	}
	if err := pty.Resize(cols, rows); err != nil {
		_ = pty.Close()
		return nil, err
	}
	argv := append([]string{"-config", e.cfg, "tui"}, args...)
	cmd := pty.Command(e.bin, argv...)
	cmd.Dir = e.work
	cmd.Env = append(os.Environ(), "GOHARNESS_HOME="+home, "DEEPSEEK_API_KEY=", "GOHARNESS_TUI_LOG=debug")
	if err := cmd.Start(); err != nil {
		_ = pty.Close()
		return nil, err
	}
	s := &session{pty: pty, cmd: cmd, scr: newScreen(cols, rows), done: make(chan error, 1), home: home}
	go func() { _, _ = io.Copy(s.scr, pty) }()
	go func() { s.done <- cmd.Wait() }()
	return s, nil
}

func (s *session) send(keys string) error {
	_, err := s.pty.Write([]byte(keys))
	return err
}

// typeText sends text one rune at a time (as a user would type).
func (s *session) typeText(text string) error {
	for _, r := range text {
		if err := s.send(string(r)); err != nil {
			return err
		}
		time.Sleep(10 * time.Millisecond) // > the composer's paste-burst gap
	}
	return nil
}

func (s *session) waitFor(want string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(s.scr.Text(), want) {
			return nil
		}
		select {
		case err := <-s.done:
			s.done <- err
			return fmt.Errorf("process exited (%v) before %q appeared\n%s", err, want, s.scr.Text())
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for %q\n--- screen ---\n%s\n--- log ---\n%s", want, s.scr.Text(), s.logTail())
}

func (s *session) waitGone(text string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !strings.Contains(s.scr.Text(), text) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%q still on screen\n%s", text, s.scr.Text())
}

func (s *session) waitExit(timeout time.Duration) error {
	select {
	case err := <-s.done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("process did not exit\n%s", s.scr.Text())
	}
}

func (s *session) close() {
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	_ = s.pty.Close()
}

func (s *session) logTail() string {
	b, err := os.ReadFile(filepath.Join(s.home, "logs", "tui.log"))
	if err != nil {
		return "(no log)"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 15 {
		lines = lines[len(lines)-15:]
	}
	return strings.Join(lines, "\n")
}

func (s *session) dump(name string) {
	if *verbose {
		fmt.Printf("--- %s screen ---\n%s\n", name, s.scr.Text())
	}
}

type scenario struct {
	name string
	run  func(harnessEnv) error
}

// optIn scenarios only run when named with -scenario.
var optIn = map[string]bool{"long": true}

var scenarios = []scenario{
	{"chat", scenarioChat},
	{"approval", scenarioApproval},
	{"approval-run", scenarioApprovalRun},
	{"ask", scenarioAsk},
	{"modes", scenarioModes},
	{"help", scenarioHelp},
	{"copy", scenarioCopy},
	{"resume", scenarioResume},
	{"subagent", scenarioSubagent},
	{"rewind", scenarioRewind},
	{"continue", scenarioContinue},
	{"model", scenarioModel},
	{"schedule", scenarioSchedule},
	{"goal", scenarioGoal},
	{"attach", scenarioAttach},
	{"shipped", scenarioShipped},
	{"scroll", scenarioScroll},
	{"think", scenarioThink},
	{"todo", scenarioTodo},
	{"plan", scenarioPlan},
	{"edit", scenarioEdit},
	{"workflow", scenarioWorkflow},
	{"send-message", scenarioSendMessage},
	{"title", scenarioTitle},
	{"long", scenarioLong},
}

// scenarioAttach: a separate `serve` process owns the plugin tree; the
// TUI attaches over the browser wire (-attach) and runs a turn.
func scenarioAttach(e harnessEnv) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	_, port, _ := net.SplitHostPort(addr)

	cfg := filepath.Join(e.work, "cordis.serve.yml")
	body := strings.Replace(mockPatchedConfig, "port: 0", "port: "+port, 1)
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		return err
	}
	home, _ := os.MkdirTemp(e.work, "home-")
	serve := exec.Command(e.bin, "-config", cfg, "serve")
	serve.Dir = e.work
	serve.Env = append(os.Environ(), "GOHARNESS_HOME="+home, "DEEPSEEK_API_KEY=")
	if err := serve.Start(); err != nil {
		return err
	}
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()
	// Wait for the mux route, not just the listener: the webserver accepts
	// connections before the gateway registers /api/remote.mux (404 until
	// then; a plain GET gets 400 from the upgrader once it is there).
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/api/remote.mux")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				break
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("serve never exposed /api/remote.mux on %s", addr)
		}
		time.Sleep(100 * time.Millisecond)
	}

	tuiHome, _ := os.MkdirTemp(e.work, "home-")
	s, err := e.start(tuiHome, 100, 34, "-attach", addr)
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("attach")
	if err := s.waitFor("session: web-", 20*time.Second); err != nil {
		return err
	}
	if err := s.prompt("远程你好", "❯ 远程你好"); err != nil {
		return err
	}
	return s.waitFor("● （mock）我收到了：远程你好", 15*time.Second)
}

// scenarioModel: /model lists models; picking one updates the footer.
func scenarioModel(e harnessEnv) error {
	s, err := e.ready("model")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("model")
	if err := s.waitFor("mock-1", 10*time.Second); err != nil {
		return err
	}
	if err := s.prompt("/model", "❯ /model"); err != nil {
		return err
	}
	if err := s.waitFor("Mock Model ✓", 10*time.Second); err != nil {
		return err
	}
	if err := s.typeText("mock vision"); err != nil {
		return err
	}
	if err := s.waitFor("❯ Mock Vision", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	return s.waitFor("mock-vision", 10*time.Second)
}

// scenarioSchedule: a created reminder shows in the footer; /schedule
// deletes it after confirmation.
func scenarioSchedule(e harnessEnv) error {
	s, err := e.ready("schedule")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("schedule")
	call := `mocktool schedule_create {"title":"drink-water","prompt":"记得喝水","every_seconds":3600}`
	if err := s.prompt(call, "drink-water"); err != nil {
		return err
	}
	if err := s.waitFor("⏰ 1", 15*time.Second); err != nil {
		return err
	}
	if err := s.prompt("/schedule", "❯ /schedule"); err != nil {
		return err
	}
	if err := s.waitFor("❯ drink-water", 10*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	if err := s.waitFor("Delete “drink-water”?", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil { // Yes
		return err
	}
	return s.waitGone("⏰ 1", 10*time.Second)
}

// scenarioGoal: /goal arms a goal and the goal bar appears.
func scenarioGoal(e harnessEnv) error {
	s, err := e.ready("goal")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("goal")
	if err := s.prompt("/goal make-tests-green", "❯ /goal make-tests-green"); err != nil {
		return err
	}
	return s.waitFor("◎ Goal: make-tests-green", 10*time.Second)
}

// scenarioResume: rename a session, start a new one, /resume it by
// filtering the picker.
func scenarioResume(e harnessEnv) error {
	s, err := e.ready("resume")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("resume")
	if err := s.prompt("第一轮会话", "❯ 第一轮会话"); err != nil {
		return err
	}
	if err := s.waitFor("● （mock）我收到了：第一轮会话", 10*time.Second); err != nil {
		return err
	}
	if err := s.prompt("/rename alpha-session", "❯ /rename alpha-session"); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond)
	if err := s.prompt("/clear", "❯ /clear"); err != nil {
		return err
	}
	if err := s.waitGone("第一轮会话", 10*time.Second); err != nil {
		return err
	}
	if err := s.prompt("/resume", "❯ /resume"); err != nil {
		return err
	}
	if err := s.waitFor("Resume a session", 10*time.Second); err != nil {
		return err
	}
	if err := s.typeText("alpha"); err != nil {
		return err
	}
	if err := s.waitFor("❯ alpha-session", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	return s.waitFor("● （mock）我收到了：第一轮会话", 10*time.Second)
}

// scenarioSubagent: a subagent call renders as a Task row with the
// child's result; /agents opens the child transcript, esc returns.
func scenarioSubagent(e harnessEnv) error {
	s, err := e.ready("subagent")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("subagent")
	call := `mocktool subagent {"description":"look around","prompt":"你好子代理"}`
	if err := s.prompt(call, "你好子代理"); err != nil {
		return err
	}
	for _, want := range []string{"● Task(look around)", "Done (0 tool uses"} {
		if err := s.waitFor(want, 15*time.Second); err != nil {
			return err
		}
	}
	if err := s.prompt("/agents", "❯ /agents"); err != nil {
		return err
	}
	if err := s.waitFor("❯ look around", 10*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	for _, want := range []string{"viewing subagent transcript", "● （mock）我收到了：你好子代理"} {
		if err := s.waitFor(want, 10*time.Second); err != nil {
			return err
		}
	}
	if err := s.send("\x1b"); err != nil {
		return err
	}
	if err := s.waitGone("viewing subagent transcript", 5*time.Second); err != nil {
		return err
	}
	return s.waitFor("● Task(look around)", 5*time.Second)
}

// scenarioRewind: esc esc lists earlier prompts; picking one forks the
// session before that turn and restores the prompt to the composer.
func scenarioRewind(e harnessEnv) error {
	s, err := e.ready("rewind")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("rewind")
	for _, p := range []string{"alpha-one", "beta-two"} {
		if err := s.prompt(p, "❯ "+p); err != nil {
			return err
		}
		if err := s.waitFor("● （mock）我收到了："+p, 10*time.Second); err != nil {
			return err
		}
	}
	if err := s.send("\x1b"); err != nil {
		return err
	}
	time.Sleep(100 * time.Millisecond)
	if err := s.send("\x1b"); err != nil {
		return err
	}
	if err := s.waitFor("Restore the conversation to before:", 5*time.Second); err != nil {
		return err
	}
	if err := s.waitFor("❯ beta-two", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	if err := s.waitGone("我收到了：beta-two", 10*time.Second); err != nil {
		return err
	}
	if err := s.waitFor("我收到了：alpha-one", 5*time.Second); err != nil {
		return err
	}
	return s.waitFor("\n❯ beta-two", 5*time.Second) // prompt restored in the composer (column 0)
}

// scenarioContinue: -continue reattaches the latest session in the cwd.
func scenarioContinue(e harnessEnv) error {
	home, _ := os.MkdirTemp(e.work, "home-")
	s, err := e.start(home, 100, 34)
	if err != nil {
		return err
	}
	if err := s.waitFor("session: web-", 30*time.Second); err != nil {
		s.close()
		return err
	}
	if err := s.prompt("remember-me", "❯ remember-me"); err != nil {
		s.close()
		return err
	}
	if err := s.waitFor("● （mock）我收到了：remember-me", 10*time.Second); err != nil {
		s.close()
		return err
	}
	_ = s.send("\x03")
	time.Sleep(100 * time.Millisecond)
	_ = s.send("\x03")
	if err := s.waitExit(10 * time.Second); err != nil {
		s.close()
		return err
	}
	s.close()

	s2, err := e.start(home, 100, 34, "-continue")
	if err != nil {
		return err
	}
	defer s2.close()
	defer s2.dump("continue")
	return s2.waitFor("● （mock）我收到了：remember-me", 30*time.Second)
}

// scenarioModes: the slash menu completes /plan, the footer shows plan
// mode, and shift+tab cycles plan → default → auto-accept.
func scenarioModes(e harnessEnv) error {
	s, err := e.ready("modes")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("modes")
	if err := s.typeText("/pl"); err != nil {
		return err
	}
	for _, want := range []string{"/plan [off|message]", "Enter or leave plan mode"} {
		if err := s.waitFor(want, 10*time.Second); err != nil {
			return fmt.Errorf("slash menu: %w", err)
		}
	}
	if err := s.send("\t"); err != nil { // accept → "/plan "
		return err
	}
	if err := s.waitGone("Enter or leave plan mode", 5*time.Second); err != nil {
		return err
	}
	time.Sleep(30 * time.Millisecond)
	if err := s.send("\r"); err != nil {
		return err
	}
	for _, want := range []string{"❯ /plan", "Plan mode on.", "⏸ plan mode on (shift+tab to cycle)"} {
		if err := s.waitFor(want, 10*time.Second); err != nil {
			return err
		}
	}
	if err := s.send("\x1b[Z"); err != nil { // shift+tab: plan → default
		return err
	}
	if err := s.waitGone("⏸ plan mode on", 10*time.Second); err != nil {
		return err
	}
	if err := s.send("\x1b[Z"); err != nil { // default → auto-accept
		return err
	}
	return s.waitFor("⏵⏵ auto-accept on (shift+tab to cycle)", 10*time.Second)
}

// scenarioHelp: /help prints commands and shortcuts into the transcript.
func scenarioHelp(e harnessEnv) error {
	s, err := e.ready("help")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("help")
	if err := s.prompt("/help", "❯ /help"); err != nil {
		return err
	}
	for _, want := range []string{"/compact", "Shortcuts", "shift+tab", "ctrl+s"} {
		if err := s.waitFor(want, 10*time.Second); err != nil {
			return err
		}
	}
	return nil
}

// scenarioCopy: /copy puts the last response's markdown on the clipboard
// (the native Windows clipboard here: the in-box ConPTY ignores OSC 52).
func scenarioCopy(e harnessEnv) error {
	s, err := e.ready("copy")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("copy")
	if err := s.prompt("复制我", "❯ 复制我"); err != nil {
		return err
	}
	if err := s.waitFor("● （mock）我收到了：复制我", 15*time.Second); err != nil {
		return err
	}
	if err := s.prompt("/copy", "❯ /copy"); err != nil {
		return err
	}
	if err := s.waitFor("Copied last response", 10*time.Second); err != nil {
		return err
	}
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"[Console]::OutputEncoding=[Text.Encoding]::UTF8; Get-Clipboard -Raw").Output()
	if err != nil {
		return fmt.Errorf("read clipboard: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != "（mock）我收到了：复制我" {
		return fmt.Errorf("clipboard = %q", got)
	}
	return nil
}

// scenarioScroll: the scrollbar starts hidden and ctrl+s toggles it; pgup
// leaves the bottom and shows the "Jump to bottom" bar; ctrl+end returns
// to the end and hides it. (Mouse wheel / bar
// click / thumb drag are covered by tui/view/scroll_test.go: the in-box
// ConPTY drops SGR mouse input, so it cannot reach the app here.)
func scenarioScroll(e harnessEnv) error {
	s, err := e.ready("scroll")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("scroll")
	const bar = "Jump to bottom (ctrl+end)"
	for range 2 { // overflow the 34-row screen
		if err := s.prompt("/help", "❯ /help"); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err := s.waitGone("Welcome to go-harness", 10*time.Second); err != nil {
		return fmt.Errorf("transcript did not overflow: %w", err)
	}
	if strings.Contains(s.scr.Text(), "█") {
		return fmt.Errorf("scrollbar shown by default\n%s", s.scr.Text())
	}
	if err := s.send("\x13"); err != nil { // ctrl+s
		return err
	}
	if err := s.waitFor("█", 5*time.Second); err != nil {
		return fmt.Errorf("ctrl+s did not show the scrollbar: %w", err)
	}
	if err := s.send("\x13"); err != nil {
		return err
	}
	if err := s.waitGone("█", 5*time.Second); err != nil {
		return fmt.Errorf("ctrl+s did not hide the scrollbar: %w", err)
	}
	for range 3 {
		if err := s.send("\x1b[5~"); err != nil { // pgup
			return err
		}
	}
	if err := s.waitFor("Welcome to go-harness", 5*time.Second); err != nil {
		return fmt.Errorf("pgup: %w", err)
	}
	if err := s.waitFor(bar, 5*time.Second); err != nil {
		return err
	}
	s.dump("scroll (off bottom)")
	if err := s.send("\x1b[1;5F"); err != nil { // ctrl+end
		return err
	}
	if err := s.waitGone(bar, 5*time.Second); err != nil {
		return fmt.Errorf("ctrl+end: %w", err)
	}
	return s.waitGone("Welcome to go-harness", 5*time.Second)
}

// scenarioThink: reasoning never shows in the transcript (only the
// "Thinking…" spinner while it streams), not even after ctrl+o.
func scenarioThink(e harnessEnv) error {
	s, err := e.ready("think")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("think")
	if err := s.prompt("mockthink 想一想", "❯ mockthink"); err != nil {
		return err
	}
	if err := s.waitFor("Thinking…", 5*time.Second); err != nil {
		return fmt.Errorf("spinner: %w", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(s.scr.Text(), "● （mock）我收到了：想一想") {
		if strings.Contains(s.scr.Text(), "mock reasoning") {
			return fmt.Errorf("reasoning streamed into the transcript\n%s", s.scr.Text())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no reply\n%s", s.scr.Text())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := s.send("\x0f"); err != nil { // ctrl+o
		return err
	}
	time.Sleep(500 * time.Millisecond)
	if txt := s.scr.Text(); strings.Contains(txt, "Thought") || strings.Contains(txt, "mock reasoning") {
		return fmt.Errorf("thinking shown in the transcript\n%s", txt)
	}
	return nil
}

// scenarioTodo: todo_write leaves no row in the transcript (the todo
// panel above the composer, ctrl+t, shows the list).
func scenarioTodo(e harnessEnv) error {
	s, err := e.ready("todo")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("todo")
	if err := s.prompt("添加待办：写周报", "❯ 添加待办"); err != nil {
		return err
	}
	if err := s.waitFor("● 收到工具结果。", 15*time.Second); err != nil {
		return err
	}
	// The todo panel shows while the turn runs; check once it ended.
	if err := s.waitGone("esc to interrupt", 10*time.Second); err != nil {
		return err
	}
	if strings.Contains(s.scr.Text(), "Update Todos") || strings.Contains(s.scr.Text(), "☐ 写周报") {
		return fmt.Errorf("todo_write row in the transcript\n%s", s.scr.Text())
	}
	if err := s.send("\x14"); err != nil { // ctrl+t pins the todo panel
		return err
	}
	return s.waitFor("☐ 写周报", 5*time.Second)
}

// scenarioPlan: a plan taller than the screen scrolls inside its frame
// while the approval choices stay on screen.
func scenarioPlan(e harnessEnv) error {
	s, err := e.ready("plan")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("plan")
	if err := s.typeText("/plan"); err != nil {
		return err
	}
	if err := s.waitFor("Enter or leave plan mode", 10*time.Second); err != nil {
		return err
	}
	if err := s.send("\t"); err != nil {
		return err
	}
	if err := s.waitGone("Enter or leave plan mode", 5*time.Second); err != nil {
		return err
	}
	time.Sleep(30 * time.Millisecond)
	if err := s.send("\r"); err != nil {
		return err
	}
	if err := s.waitFor("Plan mode on.", 10*time.Second); err != nil {
		return err
	}
	var plan strings.Builder
	plan.WriteString(`# Plan\n`)
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&plan, `\n- step %02d`, i)
	}
	call := `mocktool exit_plan_mode {"plan":"` + plan.String() + `"}`
	if err := s.prompt(call, `50"}`); err != nil {
		return err
	}
	for _, want := range []string{"Ready to code?", "Here is go-harness's plan:", "step 01", "more lines", "Would you like to proceed?", "❯ 1."} {
		if err := s.waitFor(want, 15*time.Second); err != nil {
			return err
		}
	}
	if strings.Contains(s.scr.Text(), "step 50") {
		return fmt.Errorf("plan not clipped\n%s", s.scr.Text())
	}
	s.dump("plan (top)")
	if err := s.send("\x1b[6~"); err != nil { // pgdn
		return err
	}
	if err := s.waitGone("step 01", 5*time.Second); err != nil {
		return fmt.Errorf("pgdn: %w", err)
	}
	if err := s.send("\x1b[F"); err != nil { // end
		return err
	}
	if err := s.waitFor("step 50", 5*time.Second); err != nil {
		return fmt.Errorf("end: %w", err)
	}
	if err := s.waitFor("❯ 1.", time.Second); err != nil {
		return err
	}
	s.dump("plan (bottom)")
	if err := s.send("1"); err != nil {
		return err
	}
	return s.waitGone("Ready to code?", 10*time.Second)
}

// scenarioEdit: a finished edit shows its hunk with file line numbers
// (from the tool's before/after value) and context around the change.
func scenarioEdit(e harnessEnv) error {
	s, err := e.ready("edit")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("edit")
	var content strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&content, `row %02d\n`, i)
	}
	steps := []struct{ call, done string }{
		{`mocktool write {"file_path":"nums.txt","content":"` + content.String() + `"}`, "Wrote 12 lines to nums.txt"},
		{`mocktool edit {"file_path":"nums.txt","old_string":"row 08","new_string":"row eight"}`, "Updated nums.txt with 1 addition and 1 removal"},
	}
	for _, st := range steps {
		if err := s.prompt(st.call, `"}`); err != nil {
			return err
		}
		if err := s.approveIfAsked(st.done); err != nil {
			return err
		}
	}
	for _, want := range []string{" 5   row 05", " 8 - row 08", " 8 + row eight", "11   row 11"} {
		if err := s.waitFor(want, 5*time.Second); err != nil {
			return err
		}
	}
	if strings.Contains(s.scr.Text(), " 4   row 04") {
		return fmt.Errorf("context beyond 3 lines\n%s", s.scr.Text())
	}
	return nil
}

// approveIfAsked waits for done, answering "1" to an approval prompt
// that shows up first.
func (s *session) approveIfAsked(done string) error {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		text := s.scr.Text()
		if strings.Contains(text, done) {
			return nil
		}
		if strings.Contains(text, "Do you want to proceed?") {
			if err := s.send("1"); err != nil {
				return err
			}
			if err := s.waitGone("Do you want to proceed?", 5*time.Second); err != nil {
				return err
			}
			continue
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %q\n%s\n--- log ---\n%s", done, s.scr.Text(), s.logTail())
}

// prompt types a line, waits for the echo in the composer, then submits.
// scenarioTitle: the console title shows ✳ while idle, alternates ◐/◑
// once a second while a turn runs, and returns to ✳ when it ends.
func scenarioTitle(e harnessEnv) error {
	s, err := e.ready("title")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("title")
	const idle, run1, run2 = "✳ Go Harness", "◐ Go Harness", "◑ Go Harness"
	last := func() string {
		if ts := s.scr.Titles(); len(ts) > 0 {
			return ts[len(ts)-1]
		}
		return ""
	}
	waitTitle := func(want string, timeout time.Duration) error {
		deadline := time.Now().Add(timeout)
		for last() != want {
			if time.Now().After(deadline) {
				return fmt.Errorf("title %q, want %q (history %q)", last(), want, s.scr.Titles())
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	}
	if err := waitTitle(idle, 5*time.Second); err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	if err := s.prompt("mockdelay 3500 慢一点", "❯ mockdelay"); err != nil {
		return err
	}
	if err := waitTitle(run1, 5*time.Second); err != nil {
		return fmt.Errorf("turn start: %w", err)
	}
	start := time.Now()
	if err := waitTitle(run2, 3*time.Second); err != nil {
		return fmt.Errorf("flip: %w", err)
	}
	if d := time.Since(start); d < 700*time.Millisecond {
		return fmt.Errorf("flipped after %v, want ~1s", d)
	}
	if err := waitTitle(run1, 3*time.Second); err != nil {
		return fmt.Errorf("flip back: %w", err)
	}
	if err := s.waitFor("● （mock）我收到了：慢一点", 15*time.Second); err != nil {
		return err
	}
	if err := waitTitle(idle, 3*time.Second); err != nil {
		return fmt.Errorf("turn end: %w", err)
	}
	// Each change is written once: no repeated titles back to back.
	ts := s.scr.Titles()
	for i := 1; i < len(ts); i++ {
		if ts[i] == ts[i-1] {
			return fmt.Errorf("title %q written twice in a row (history %q)", ts[i], ts)
		}
	}
	// Quitting restores the console's original title.
	_ = s.send("\x03")
	time.Sleep(100 * time.Millisecond)
	_ = s.send("\x03")
	if err := s.waitExit(10 * time.Second); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond) // let the pty drain
	if t := last(); strings.Contains(t, "Go Harness") {
		return fmt.Errorf("title not restored on exit: %q (history %q)", t, s.scr.Titles())
	}
	return nil
}

func (s *session) prompt(text, echo string) error {
	if err := s.typeText(text); err != nil {
		return err
	}
	if err := s.waitFor(echo, 5*time.Second); err != nil {
		return fmt.Errorf("composer echo: %w", err)
	}
	time.Sleep(30 * time.Millisecond)
	return s.send("\r")
}

func (e harnessEnv) ready(name string) (*session, error) {
	home, _ := os.MkdirTemp(e.work, "home-")
	s, err := e.start(home, 100, 34)
	if err != nil {
		return nil, err
	}
	if err := s.waitFor("session: web-", 30*time.Second); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// scenarioApproval: the mock's "执行" calls bash (approval-gated); the
// permission prompt replaces the composer; "2" rejects and the transcript
// shows the denied call.
func scenarioApproval(e harnessEnv) error {
	s, err := e.ready("approval")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("approval")
	if err := s.prompt("执行", "❯ 执行"); err != nil {
		return err
	}
	for _, want := range []string{"Bash command", "echo mock-bash-ok", "Do you want to proceed?", "❯ 1. Yes"} {
		if err := s.waitFor(want, 15*time.Second); err != nil {
			return err
		}
	}
	if err := s.send("2"); err != nil {
		return err
	}
	if err := s.waitFor("tool not approved", 10*time.Second); err != nil {
		return err
	}
	if err := s.waitGone("Do you want to proceed?", 5*time.Second); err != nil {
		return err
	}
	return s.waitFor("● 收到工具结果。", 10*time.Second)
}

// scenarioApprovalRun: approving the same bash call runs it through the
// sandbox runner (confine); the output must come back instead of the old
// STATUS_DLL_INIT_FAILED exit (3221225794).
func scenarioApprovalRun(e harnessEnv) error {
	s, err := e.ready("approval-run")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("approval-run")
	if err := s.prompt("执行", "❯ 执行"); err != nil {
		return err
	}
	if err := s.waitFor("❯ 1. Yes", 15*time.Second); err != nil {
		return err
	}
	if err := s.send("1"); err != nil {
		return err
	}
	if err := s.waitGone("Do you want to proceed?", 5*time.Second); err != nil {
		return err
	}
	if err := s.waitFor("● 收到工具结果。", 20*time.Second); err != nil {
		return err
	}
	if strings.Contains(s.scr.Text(), "3221225794") {
		return fmt.Errorf("bash exited with STATUS_DLL_INIT_FAILED")
	}
	return s.waitFor("⎿  mock-bash-ok", 5*time.Second)
}

// scenarioAsk: ask_user_question renders a numbered choice panel; "2"
// answers and the turn continues.
func scenarioAsk(e harnessEnv) error {
	s, err := e.ready("ask")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("ask")
	call := `mocktool ask_user_question {"questions":[{"id":"q1","header":"Color","question":"Pick a color?","options":[{"label":"Red"},{"label":"Blue","description":"calm"}]}]}`
	if err := s.prompt(call, "Pick a color"); err != nil {
		return err
	}
	for _, want := range []string{"Color", "Pick a color?", "❯ 1. Red", "2. Blue", "calm", "3. Type something."} {
		if err := s.waitFor(want, 15*time.Second); err != nil {
			return err
		}
	}
	if err := s.send("2"); err != nil {
		return err
	}
	if err := s.waitGone("❯ 1. Red", 10*time.Second); err != nil {
		return err
	}
	if err := s.waitFor(`"selected":["Blue"]`, 10*time.Second); err != nil {
		return err
	}
	return s.waitFor("● 收到工具结果。", 10*time.Second)
}

// scenarioChat: boot, send a CJK prompt, see the mock reply, quit with
// Ctrl-C twice (exit status 0).
func scenarioChat(e harnessEnv) error {
	home, _ := os.MkdirTemp(e.work, "home-")
	s, err := e.start(home, 100, 30)
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("chat")
	if err := s.waitFor("Welcome to go-harness", 30*time.Second); err != nil {
		return err
	}
	if err := s.waitFor("session: web-", 10*time.Second); err != nil {
		return err
	}
	if err := s.typeText("你好"); err != nil {
		return err
	}
	if err := s.waitFor("❯ 你好", 5*time.Second); err != nil {
		return fmt.Errorf("composer echo: %w", err)
	}
	if err := s.send("\r"); err != nil {
		return err
	}
	if err := s.waitFor("● （mock）我收到了：你好", 15*time.Second); err != nil {
		return err
	}
	if err := s.send("\x03"); err != nil {
		return err
	}
	if err := s.waitFor("Press Ctrl-C again to exit", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\x03"); err != nil {
		return err
	}
	// ConPTY swallows the alternate-screen switch (it renders its own
	// buffer), so a clean exit status is the observable contract.
	if err := s.waitExit(10 * time.Second); err != nil {
		return fmt.Errorf("exit: %w", err)
	}
	return nil
}

// workflowScript fans one schema'd child out per file with pipeline() +
// an async stage (the shape of the reported broken session) and returns a
// one-line summary. Each child sleeps 1500ms in the mock before reporting
// through structured_output, so a sequential runtime needs >= 6s.
const workflowScript = `phase("count"); const t0 = Date.now(); ` +
	`const schema = {type: "object", additionalProperties: false, required: ["path", "words"], properties: {path: {type: "string"}, words: {type: "number"}}}; ` +
	`const rows = await pipeline(args.files, async (_p, f) => await agent("mockdelay 1500 mocktool structured_output " + JSON.stringify({path: f, words: f.length}), {schema: schema, label: f})); ` +
	`const ok = rows.filter(Boolean); ` +
	`return "WF counted=" + ok.length + " total=" + ok.reduce((a, r) => a + r.words, 0) + " elapsedMs=" + (Date.now() - t0);`

// scenarioWorkflow: the workflow tool runs four structured children
// concurrently and returns their real values (regression: per-file
// results came back as {} and the children ran one at a time), and the
// footer counts the running workflow children (regression: one-shot
// children were never followed, so nothing showed).
func scenarioWorkflow(e harnessEnv) error {
	s, err := e.ready("workflow")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("workflow")
	args, _ := json.Marshal(map[string]any{
		"meta":   map[string]any{"name": "e2e-count", "description": "count words per file"},
		"args":   map[string]any{"files": []string{"a.md", "bb.md", "ccc.md", "dddd.md"}},
		"script": workflowScript,
	})
	// The composer wraps this long line anywhere, so the echo check uses
	// its unwrapped head.
	if err := s.prompt("mocktool workflow "+string(args), "❯ mocktool workflow"); err != nil {
		return err
	}
	if err := s.waitFor("4 agents running", 6*time.Second); err != nil {
		return err
	}
	if err := s.approveIfAsked("收到工具结果。"); err != nil {
		return err
	}
	if err := s.waitGone("agents running", 5*time.Second); err != nil {
		return err
	}
	if err := s.send("\x0f"); err != nil { // ctrl+o: expand the tool output
		return err
	}
	const want = "WF counted=4 total=22"
	if err := s.waitFor(want, 5*time.Second); err != nil {
		return err
	}
	m := regexp.MustCompile(want + ` elapsedMs=(\d+)`).FindStringSubmatch(s.scr.Text())
	if m == nil {
		return fmt.Errorf("no elapsed figure on screen\n%s", s.scr.Text())
	}
	if ms, _ := strconv.Atoi(m[1]); ms >= 4000 {
		return fmt.Errorf("children ran sequentially: workflow took %dms for four 1500ms children", ms)
	}
	return nil
}

// scenarioSendMessage: a background child answers its parent with
// send_message (dsh 0.1.7 adjacent-Agent messaging; the child-scoped
// report tool is gone). The idle parent wakes on the steered message,
// then on the child's settlement notice.
func scenarioSendMessage(e harnessEnv) error {
	s, err := e.ready("send-message")
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("send-message")
	m := regexp.MustCompile(`session: (web-[0-9]+)`).FindStringSubmatch(s.scr.Text())
	if m == nil {
		return fmt.Errorf("no session id on screen\n%s", s.scr.Text())
	}
	childPrompt, _ := json.Marshal("mockdelay 1500 mocktool send_message " + `{"agent_id":"` + m[1] + `","message":"WORDS=153"}`)
	call := `mocktool subagent {"description":"count words","prompt":` + string(childPrompt) + `}`
	if err := s.prompt(call, "❯ mocktool subagent"); err != nil {
		return err
	}
	if err := s.waitFor("1 agent running", 6*time.Second); err != nil {
		return err
	}
	for _, want := range []string{"[agent-message] Agent ", "sent a message: WORDS=153", "[subagent-settled]"} {
		if err := s.waitFor(want, 15*time.Second); err != nil {
			return err
		}
	}
	return s.waitGone("agents running", 5*time.Second)
}
