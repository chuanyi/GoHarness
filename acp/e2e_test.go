package acphost_test

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/klauspost/compress/zstd"
)

var testCLI = flag.String("acp-cli", "", "absolute path to a built GoHarness CLI for the binary contract test")

// TestBinaryNewPromptRestartLoad drives the real `go-harness acp` binary
// over stdio: a session's turn, then a second process on the same
// GOHARNESS_HOME that loads the persisted session and continues it.
// Every stdout line must be a JSON-RPC message.
func TestBinaryNewPromptRestartLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the go-harness binary")
	}
	bin := *testCLI
	if bin == "" {
		bin = filepath.Join(t.TempDir(), "go-harness.exe")
		build := exec.Command("go", "build", "-o", bin, "../cmd/go-harness")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
	} else if !filepath.IsAbs(bin) {
		t.Fatal("-acp-cli requires an absolute path")
	}
	cfg := writeTestConfig(t)
	home := t.TempDir()
	cwd := t.TempDir()

	p1 := startAgent(t, bin, cfg, home, cwd)
	res, err := p1.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{},
		Meta: map[string]any{"systemPrompt": "e2e prompt", "model": "mock/mock-1"}})
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	sid := res.SessionId
	if r := p1.prompt(t, sid, "第一轮"); r.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("stopReason = %q", r.StopReason)
	}
	if got := messageText(p1.client.since(sid, 0)); !strings.Contains(got, "第一轮") {
		t.Fatalf("first turn text = %q", got)
	}
	// The process dies while a tool call waits for approval: the turn
	// never ends in the log.
	p1.client.mu.Lock()
	p1.client.holdAsks = true
	p1.client.mu.Unlock()
	go func() {
		_, _ = p1.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("执行")}})
	}()
	p1.client.wait(t, "permission request", func() bool { return p1.client.askCount() == 1 })
	time.Sleep(1500 * time.Millisecond) // let the session log reach the disk
	_ = p1.cmd.Process.Kill()
	<-p1.exited

	p2 := startAgent(t, bin, cfg, home, cwd)
	if _, err := p2.conn.LoadSession(context.Background(), acp.LoadSessionRequest{SessionId: sid, Cwd: cwd, McpServers: []acp.McpServer{},
		Meta: map[string]any{"systemPrompt": "e2e prompt"}}); err != nil {
		t.Fatalf("session/load: %v", err)
	}
	replayed := false
	for _, u := range p2.client.since(sid, 0) {
		if u.UserMessageChunk != nil && u.UserMessageChunk.Content.Text != nil && u.UserMessageChunk.Content.Text.Text == "第一轮" {
			replayed = true
		}
	}
	if !replayed {
		t.Fatalf("load did not replay the first turn: %+v", p2.client.since(sid, 0))
	}
	at := p2.client.mark()
	p2.prompt(t, sid, "第二轮")
	if got := messageText(p2.client.since(sid, at)); !strings.Contains(got, "第二轮") {
		t.Fatalf("second turn text = %q", got)
	}
	p2.stop(t)
	// Loading closed the interrupted turn (dsh interruptedTurnClosers): the
	// dangling bash call got a result and the turn an end.
	log := sessionLog(t, filepath.Join(home, "sessions", string(sid)+".jsonl.zst"))
	if !strings.Contains(log, `"interrupted-tool-result-call_bash`) || !strings.Contains(log, `"kind":"interrupted"`) {
		t.Fatalf("no interrupted closers in the session log:\n%s", tail(log, 3000))
	}
	if n := p1.junk() + p2.junk(); n > 0 {
		t.Fatalf("%d non-protocol stdout lines: %v %v", n, p1.junkLines, p2.junkLines)
	}
}

type agentProc struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	conn      *acp.ClientSideConnection
	client    *fakeClient
	mu        sync.Mutex
	junkLines []string
	exited    chan struct{}
	waitErr   error
}

func startAgent(t *testing.T, bin, cfg, home, cwd string) *agentProc {
	t.Helper()
	cmd := exec.Command(bin, "-config", cfg, "acp")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GOHARNESS_HOME="+home, "GOHARNESS_CONFIG=")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	logf, err := os.Create(filepath.Join(t.TempDir(), "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		t.Fatal(err)
	}
	p := &agentProc{cmd: cmd, stdin: stdin, client: newFakeClient(), exited: make(chan struct{})}
	pr, pw := io.Pipe()
	go func() { // check every stdout line, then hand it to the SDK
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 10<<20)
		for sc.Scan() {
			line := sc.Bytes()
			var msg map[string]any
			if json.Unmarshal(line, &msg) != nil || msg["jsonrpc"] != "2.0" {
				p.mu.Lock()
				p.junkLines = append(p.junkLines, string(line))
				p.mu.Unlock()
				continue
			}
			if _, err := pw.Write(append(append([]byte{}, line...), '\n')); err != nil {
				break
			}
		}
		_ = pw.CloseWithError(sc.Err())
		// StdoutPipe must drain before Wait closes the descriptor.
		p.waitErr = cmd.Wait()
		_ = logf.Close()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = pr.Close()
		select {
		case <-p.exited:
		case <-time.After(time.Second):
			t.Log("agent still running at cleanup; terminating")
			_ = cmd.Process.Kill()
			<-p.exited
		}
		_ = stdin.Close()
		if t.Failed() {
			t.Logf("agent %s pid=%d exit=%#x wait=%v", bin, cmd.Process.Pid, cmd.ProcessState.ExitCode(), p.waitErr)
			b, _ := os.ReadFile(logf.Name())
			t.Logf("agent stderr tail:\n%s", tail(string(b), 3000))
		}
	})
	p.conn = acp.NewClientSideConnection(p.client, stdin, pr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	init, err := p.conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !init.AgentCapabilities.LoadSession {
		t.Fatal("binary does not advertise loadSession")
	}
	return p
}

func (p *agentProc) prompt(t *testing.T, sid acp.SessionId, text string) acp.PromptResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := p.conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
	if err != nil {
		t.Fatalf("session/prompt %q: %v", text, err)
	}
	return res
}

// stop closes stdin: the agent exits on its own.
func (p *agentProc) stop(t *testing.T) {
	t.Helper()
	_ = p.stdin.Close()
	select {
	case <-p.exited:
		if p.waitErr != nil {
			t.Fatalf("agent exit: %v", p.waitErr)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("agent did not exit after stdin closed")
	}
}

func (p *agentProc) junk() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.junkLines)
}

// sessionLog reads a persisted session file (zstd JSON lines).
func sessionLog(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	b, err := io.ReadAll(zr)
	if err != nil && len(b) == 0 {
		t.Fatal(err)
	}
	return string(b)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
