// Wire + behavior tests for the commands registry.
package commands_test

import (
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	commands "go-harness/interaction/commands"
)

// mountAll wires session + commands into a fresh cordis context.
func mountAll(t *testing.T) (*cordis.Context, *session.Store, *commands.Runtime) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(commands.Plugin(), nil); err != nil {
		t.Fatalf("mount commands: %v", err)
	}
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		t.Fatal("commands service missing")
	}
	return ctx, store, rt
}

// TestParseCommandBasic checks the slash regex parses correctly.
func TestParseCommandBasic(t *testing.T) {
	if r := commands.ParseCommandForTest("/hello"); r == nil || r.Name != "hello" || r.RawInput != "" {
		t.Errorf("plain /hello: %+v", r)
	}
	if r := commands.ParseCommandForTest("/hello world"); r == nil || r.Name != "hello" || r.RawInput != " world" {
		t.Errorf("/hello world: %+v", r)
	}
	if r := commands.ParseCommandForTest("hello world"); r != nil {
		t.Errorf("non-slash must not parse: %+v", r)
	}
	if r := commands.ParseCommandForTest("/Hello"); r != nil {
		t.Errorf("capital must not parse: %+v", r)
	}
	// /abcx is a legitimate command name (with no raw input).
	if r := commands.ParseCommandForTest("/abcx"); r == nil || r.Name != "abcx" || r.RawInput != "" {
		t.Errorf("/abcx: %+v", r)
	}
}

// TestRegisterAndList registers two and verifies sort order.
func TestRegisterAndList(t *testing.T) {
	_, _, rt := mountAll(t)
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "ping",
		Description: "ping test",
		Handler: func(commands.CommandInvocation) (commands.CommandResult, error) {
			return commands.CommandResult{Kind: commands.ResultSuccess, Text: "pong"}, nil
		},
	}); err != nil {
		t.Fatalf("Register ping: %v", err)
	}
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "alpha",
		Description: "alpha test",
		Handler: func(commands.CommandInvocation) (commands.CommandResult, error) {
			return commands.CommandResult{Kind: commands.ResultSuccess, Text: "a"}, nil
		},
	}); err != nil {
		t.Fatalf("Register alpha: %v", err)
	}
	list := rt.List()
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "ping" {
		t.Errorf("list order: %+v", list)
	}
}

// TestRegisterDuplicateRejected ensures loud failure.
func TestRegisterDuplicateRejected(t *testing.T) {
	_, _, rt := mountAll(t)
	def := commands.CommandDefinition{
		Name:        "dup",
		Description: "first",
		Handler:     func(commands.CommandInvocation) (commands.CommandResult, error) { return commands.CommandResult{}, nil },
	}
	if _, err := rt.Register(def); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if _, err := rt.Register(def); err == nil {
		t.Fatal("duplicate must fail")
	}
}

// TestExecuteHappyPath runs /hello world and verifies the lifecycle
// events land in the session log.
func TestExecuteHappyPath(t *testing.T) {
	_, store, rt := mountAll(t)
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "hello",
		Description: "echo",
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			return commands.CommandResult{Kind: commands.ResultSuccess, Text: "got: " + inv.RawInput}, nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	exec, err := rt.Execute(sess, "/hello world")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if exec == nil {
		t.Fatal("expected execution, got nil")
	}
	if !strings.HasPrefix(exec.Result.Text, "got:  world") {
		t.Errorf("result text: %q", exec.Result.Text)
	}
	// Lifecycle: command/run (seq 0) + command/done (seq 1).
	events := sess.Events()
	if len(events) != 2 {
		t.Fatalf("events: want 2, got %d", len(events))
	}
	if events[0].Type != "command/run" {
		t.Errorf("event[0].Type: want command/run, got %q", events[0].Type)
	}
	if events[1].Type != "command/done" {
		t.Errorf("event[1].Type: want command/done, got %q", events[1].Type)
	}
}

// TestExecuteUnknownCommand returns nil (caller treats as 404).
func TestExecuteUnknownCommand(t *testing.T) {
	_, store, rt := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	exec, err := rt.Execute(sess, "/unknown")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if exec != nil {
		t.Errorf("unknown should yield nil exec, got %+v", exec)
	}
}

// TestExecuteSyntaxError returns nil for non-slash input.
func TestExecuteSyntaxError(t *testing.T) {
	_, store, rt := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	exec, err := rt.Execute(sess, "plain message")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if exec != nil {
		t.Errorf("plain must yield nil exec")
	}
}

// TestExecuteHandlerError settles kind:error with the thrown message.
func TestExecuteHandlerError(t *testing.T) {
	_, store, rt := mountAll(t)
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "boom",
		Description: "throws",
		Handler: func(commands.CommandInvocation) (commands.CommandResult, error) {
			return commands.CommandResult{}, &boomErr{}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	exec, err := rt.Execute(sess, "/boom")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if exec.Result.Kind != commands.ResultError {
		t.Errorf("kind: want error, got %q", exec.Result.Kind)
	}
	if exec.Result.Text == "" {
		t.Error("error text must be non-empty")
	}
}

type boomErr struct{}

func (b *boomErr) Error() string { return "boom" }

// TestRecordInputFalse suppresses args from command/run.
func TestRecordInputFalse(t *testing.T) {
	_, store, rt := mountAll(t)
	f := false
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "secret",
		Description: "hidden args",
		RecordInput: &f,
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			return commands.CommandResult{Kind: commands.ResultSuccess, Text: "ok"}, nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	_, _ = rt.Execute(sess, "/secret my-input")
	ev := sess.Events()[0]
	m, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data not a map: %T", ev.Data)
	}
	if _, has := m["args"]; has {
		t.Errorf("recordInput=false must omit args, got %+v", m)
	}
}

// dsh 0.1.7 commands.execute(agent, line, submittedAttachments): a command
// that does not declare attachment input settles as an error after its
// command/run record, and its handler never runs. An unknown command with
// attachments still resolves to nil (undefined on the wire).
func TestExecuteSubmitted_RefusesAttachments(t *testing.T) {
	_, store, rt := mountAll(t)
	ran := false
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "goal",
		Description: "set a goal",
		Handler: func(commands.CommandInvocation) (commands.CommandResult, error) {
			ran = true
			return commands.CommandResult{Kind: commands.ResultSuccess}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	exec, err := rt.ExecuteSubmitted(sess, "/goal ship it", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("handler ran despite refused attachments")
	}
	if exec == nil || exec.Result.Kind != commands.ResultError || exec.Result.Text != "/goal does not accept attachments" {
		t.Fatalf("exec = %+v", exec)
	}
	var types []string
	for _, ev := range sess.Events() {
		types = append(types, ev.Type)
	}
	if got := strings.Join(types, ","); got != "command/run,command/done" {
		t.Fatalf("lifecycle = %s", got)
	}
	if exec, _ := rt.ExecuteSubmitted(sess, "/nope", 1); exec != nil {
		t.Fatalf("unknown command resolved: %+v", exec)
	}
}
