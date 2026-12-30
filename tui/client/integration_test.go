package client_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	_ "go-harness/boot" // plugin registry (blank imports)
	sandboxlocal "go-harness/core/sandbox-local"
	"go-harness/infra/httpserver"
	tuihost "go-harness/tui"
	"go-harness/tui/client"
)

// TestMain serves the sandbox runner re-exec: the Windows ACL sandbox
// spawns os.Executable() with `confine …`, which under `go test` is this
// test binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "confine" {
		os.Exit(sandboxlocal.RunConfine(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// bootTUITree mounts the real cordis.yml through the same include the
// shipped cordis.tui.yml uses, patched for an offline test: mock model,
// no MCP subprocess, random port. Returns the TUI host.
func bootTUITree(t *testing.T) *tuihost.Host {
	t.Helper()
	if testing.Short() {
		t.Skip("boots the full plugin tree")
	}
	host, _ := bootRouteTree(t, t.TempDir(), "config: {provider: mock, model: mock-1}")
	return host
}

func bootRouteTree(t *testing.T, home, patch string) (*tuihost.Host, *cordis.Context) {
	t.Helper()
	t.Setenv("GOHARNESS_HOME", home)
	dir := t.TempDir()
	base, err := os.ReadFile(filepath.Join("..", "..", "cordis.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cordis.yml"), base, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := `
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
      ` + patch + `
- id: tui
  name: tui
`
	path := filepath.Join(dir, "cordis.tui.yml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx.Dispose() })
	host, ok := cordis.GetAs[*tuihost.Host](ctx, tuihost.ServiceName)
	if !ok {
		t.Fatal("tui host not provided")
	}
	if srv, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer"); ok {
		lastServer = srv
	}
	return host, ctx
}

// lastServer is the booted tree's HTTP server (for WS attach tests).
var lastServer *httpserver.Server

// pump drains store updates on the test goroutine (the store's owner)
// until cond holds.
func pump(t *testing.T, s *client.Store, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !cond() {
		select {
		case u, ok := <-s.Updates():
			if !ok {
				t.Fatalf("%s: updates closed", what)
			}
			s.Handle(u)
		case <-deadline:
			t.Fatalf("%s: timed out; status=%q %s items=%s", what, s.Status, convState(s), dumpItems(s))
		}
	}
}

func dumpItems(s *client.Store) string {
	if s.Conv == nil {
		return "<no conversation>"
	}
	var b strings.Builder
	for _, it := range s.Conv.Items {
		b.WriteString("\n  ")
		b.WriteString(it.Key)
		b.WriteString(" ")
		switch it.Kind {
		case client.ItemTool:
			b.WriteString("tool " + it.Tool.Name + " " + it.Tool.Output)
		default:
			b.WriteString(it.Text)
		}
	}
	return b.String()
}

func lastOf(s *client.Store, kind client.ItemKind) *client.Item {
	if s.Conv == nil {
		return nil
	}
	for i := len(s.Conv.Items) - 1; i >= 0; i-- {
		if s.Conv.Items[i].Kind == kind {
			return s.Conv.Items[i]
		}
	}
	return nil
}

func TestStoreDrivesRealHostTurn(t *testing.T) {
	host := bootTUITree(t)
	s := client.NewStore(host.Transport(), t.TempDir())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	created := errPending
	s.NewSession(func(err error) { created = err })
	pump(t, s, "session created + snapshot", func() bool {
		return created != errPending && s.Conv != nil && s.Conv.Header.ID != ""
	})
	if created != nil {
		t.Fatal(created)
	}

	s.Prompt("你好")
	pump(t, s, "mock reply", func() bool {
		a := lastOf(s, client.ItemAssistant)
		return a != nil && strings.Contains(a.Text, "（mock）我收到了：你好") && !s.Conv.Running
	})
	if u := lastOf(s, client.ItemUser); u == nil || u.Text != "你好" {
		t.Fatalf("user row missing: %s", dumpItems(s))
	}
}

func TestStoreAnswersApprovalWaterfall(t *testing.T) {
	host := bootTUITree(t)
	s := client.NewStore(host.Transport(), t.TempDir())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.NewSession(nil)
	pump(t, s, "snapshot", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" })

	// The mock answers "执行" with a bash call (approval-gated).
	s.Prompt("执行")
	pump(t, s, "approval ask", func() bool { return s.CurrentAsk() != nil })
	ask := s.CurrentAsk()
	if ask.Kind != client.AskApproval || ask.Approval.ToolName == "" {
		t.Fatalf("ask = %+v", ask)
	}
	// Reject: deterministic (no shell) and proves the answer reached the
	// approval gate — the tool fails and the turn closes.
	s.AnswerApproval(ask, client.ApprovalReject)
	pump(t, s, "denied tool + turn end", func() bool {
		tool := lastOf(s, client.ItemTool)
		return tool != nil && tool.Tool.Status >= client.ToolDone && !s.Conv.Running
	})
	if tool := lastOf(s, client.ItemTool); tool.Tool.Status != client.ToolFailed {
		t.Fatalf("denied tool status=%d output=%q value=%s", tool.Tool.Status, tool.Tool.Output, tool.Tool.Value)
	}
	if s.CurrentAsk() != nil {
		t.Fatalf("ask still pending after answer")
	}
}

func TestStoreCancelEndsTurnAndDropsAsk(t *testing.T) {
	host := bootTUITree(t)
	s := client.NewStore(host.Transport(), t.TempDir())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.NewSession(nil)
	pump(t, s, "snapshot", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" })
	s.Prompt("执行")
	pump(t, s, "approval ask", func() bool { return s.CurrentAsk() != nil })
	s.Cancel()
	pump(t, s, "turn canceled", func() bool { return !s.Conv.Running })
	if s.CurrentAsk() != nil {
		t.Fatalf("ask survived the canceled turn")
	}
	var interrupted bool
	for _, it := range s.Conv.Items {
		interrupted = interrupted || (it.Kind == client.ItemNotice && it.Text == "Interrupted by user")
	}
	if !interrupted {
		t.Fatalf("no interrupt notice: %s", dumpItems(s))
	}
}

type pendingErr struct{}

func (pendingErr) Error() string { return "pending" }

var errPending error = pendingErr{}

func convState(s *client.Store) string {
	if s.Conv == nil {
		return ""
	}
	return fmt.Sprintf("running=%v plan=%+v perm=%q raw-plan=%s", s.Conv.Running, s.Conv.Plan, s.Conv.Permission.CurrentValue, s.Conv.Projections["plan"])
}
