package todo

// Tests for the todo_write tool surface (dsh tool-todo parity: single tool,
// whole-list replacement, validation, output shape with counts).

import (
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// newToolRuntime mounts a fresh ToolRuntime so the test owns the registry.
func newToolRuntime(t *testing.T) (*cordis.Context, *tools.ToolRuntime) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	return ctx, rt
}

func execTodo(t *testing.T, rt *tools.ToolRuntime, sess *session.Session, argsJSON string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c",
		Name:      "todo_write",
		Arguments: losslessjson.MustUnmarshal([]byte(argsJSON)),
		Session:   sess,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return res
}

func TestRegisterWritesAndShape(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	if err := Register(ctx, rt, true); err != nil {
		t.Fatalf("Register: %v", err)
	}
	def, ok := rt.Get("todo_write")
	if !ok {
		t.Fatal("todo_write not registered")
	}
	if def.Name != "todo_write" {
		t.Fatalf("name = %q", def.Name)
	}
	// description must mention both the whole-list rule and the status set
	// (dsh parity for the model prompt).
	for _, want := range []string{"REPLACES", "pending", "in_progress", "completed"} {
		if !strings.Contains(def.Description, want) {
			t.Fatalf("description missing %q: %s", want, def.Description)
		}
	}
}

func TestToolWholeListReplace(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	if err := Register(ctx, rt, true); err != nil {
		t.Fatal(err)
	}
	sess := session.FromLog(session.Header{ID: "s1"}, nil)

	// First write: a single pending item.
	res := execTodo(t, rt, sess, `{"todos":[{"content":"write report","status":"pending"}]}`)
	if res.IsError {
		t.Fatalf("first write: %+v", res)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("value shape: %T", res.Value)
	}
	todos, _ := m["todos"].([]any)
	if len(todos) != 1 {
		t.Fatalf("todos count = %d", len(todos))
	}
	first, _ := todos[0].(map[string]any)
	if c, _ := first["content"].(string); c != "write report" {
		t.Fatalf("first content = %v", first["content"])
	}
	counts, _ := m["counts"].(map[string]any)
	if counts["pending"].(int) != 1 || counts["inProgress"].(int) != 0 || counts["completed"].(int) != 0 {
		t.Fatalf("counts: %+v", counts)
	}

	// Second write: a totally different list — the cache must replace, not
	// append (dsh whole-list semantics).
	res = execTodo(t, rt, sess, `{"todos":[{"content":"a","status":"completed"},{"content":"b","status":"in_progress"}]}`)
	if res.IsError {
		t.Fatalf("second write: %+v", res)
	}
	m = res.Value.(map[string]any)
	rawTodos, _ := m["todos"].([]any)
	if len(rawTodos) != 2 {
		t.Fatalf("replace failed: %+v", rawTodos)
	}
	if first, _ := rawTodos[0].(map[string]any); first["content"] != "a" {
		t.Fatalf("first content = %v", first["content"])
	}
	counts = m["counts"].(map[string]any)
	if counts["pending"].(int) != 0 || counts["inProgress"].(int) != 1 || counts["completed"].(int) != 1 {
		t.Fatalf("counts after replace: %+v", counts)
	}

	// Session log: exactly two todo/write events (last-wins fold).
	var writes int
	for _, ev := range sess.Events() {
		if ev.Type == WriteEventType {
			writes++
		}
	}
	if writes != 2 {
		t.Fatalf("todo/write events = %d", writes)
	}
}

func TestToolRejectsEmptyContent(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	_ = Register(ctx, rt, true)
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	res := execTodo(t, rt, sess, `{"todos":[{"content":"   ","status":"pending"}]}`)
	// Validation failures return a structured error value (dsh: throw →
	// caught → error result); the runtime sees it as success, the caller
	// reads the code field.
	code, _ := res.Value.(map[string]any)["code"].(string)
	if code != "invalid_todo" {
		t.Fatalf("expected code=invalid_todo, got %+v", res.Value)
	}
}

func TestToolRejectsDuplicateContent(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	_ = Register(ctx, rt, true)
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	res := execTodo(t, rt, sess, `{"todos":[{"content":"dup","status":"pending"},{"content":"dup","status":"completed"}]}`)
	code, _ := res.Value.(map[string]any)["code"].(string)
	if code != "invalid_todo" {
		t.Fatalf("expected code=invalid_todo, got %+v", res.Value)
	}
}

func TestToolSingleActivePolicyEnforced(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	// allowParallel = false (the strict deployment choice).
	_ = Register(ctx, rt, false)
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	res := execTodo(t, rt, sess, `{"todos":[{"content":"a","status":"in_progress"},{"content":"b","status":"in_progress"}]}`)
	m, _ := res.Value.(map[string]any)
	code, _ := m["code"].(string)
	if code != "invalid_todo" {
		t.Fatalf("expected code=invalid_todo under single-active, got %+v", res.Value)
	}
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "at most one task may be in_progress") {
		t.Fatalf("message mismatch: %q", msg)
	}
}

func TestToolParallelPolicyAcceptsMultiActive(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	_ = Register(ctx, rt, true)
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	res := execTodo(t, rt, sess, `{"todos":[{"content":"a","status":"in_progress"},{"content":"b","status":"in_progress"}]}`)
	if code, _ := res.Value.(map[string]any)["code"].(string); code == "invalid_todo" {
		t.Fatalf("parallel policy should accept: %+v", res.Value)
	}
}

func TestToolRejectsUnknownStatus(t *testing.T) {
	ctx, rt := newToolRuntime(t)
	_ = Register(ctx, rt, true)
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	res := execTodo(t, rt, sess, `{"todos":[{"content":"a","status":"done"}]}`)
	code, _ := res.Value.(map[string]any)["code"].(string)
	if code != "invalid_todo" {
		t.Fatalf("expected code=invalid_todo on unknown status, got %+v", res.Value)
	}
}

func TestToolRenderCountsText(t *testing.T) {
	// The render function is what the model sees in the tool-result content;
	// it must carry the counts (dsh render: "Updated todo list: N pending, ...")
	def := &tools.ToolDefinition{
		Name:        "todo_write",             //nolint:govet // unusedwrite
		Description: composeDescription(true), //nolint:govet // unusedwrite
		Render:      renderResult,
	}
	out, err := def.Render(nil, map[string]any{
		"todos": []any{map[string]any{"content": "a", "status": "pending"}},
		"counts": map[string]any{
			"pending":    1,
			"inProgress": 2,
			"completed":  3,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("content blocks = %d", len(out))
	}
	text := out[0].Text
	for _, want := range []string{"1 pending", "2 in progress", "3 completed"} {
		if !strings.Contains(text, want) {
			t.Fatalf("render missing %q: %q", want, text)
		}
	}
}

func TestToolRejectsNonAgentCaller(t *testing.T) {
	// No owning session: the executor must surface an internal error rather
	// than silently no-op (dsh: "todo_write requires an owning agent session").
	ctx, rt := newToolRuntime(t)
	_ = Register(ctx, rt, true)
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c",
		Name:      "todo_write",
		Arguments: map[string]any{"todos": []any{}},
		// Session: nil
	})
	if err != nil {
		t.Fatalf("non-agent execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected error result, got %+v", res)
	}
	if !strings.Contains(res.Error, "owning agent session") {
		t.Fatalf("message missing: %q", res.Error)
	}
}

func TestPluginMountsAndDisposesTool(t *testing.T) {
	// End-to-end: mount the tool-todo plugin on a minimal cordis ctx and
	// verify the tool is registered, then disposed when the fiber unloads.
	ctx := cordis.New()
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("sessions", session.NewStore(ctx), nil); err != nil {
		t.Fatal(err)
	}
	fiber, err := ctx.Plugin(Plugin(), map[string]any{"allowParallelInProgress": false})
	if err != nil {
		t.Fatalf("plugin: %v", err)
	}
	if err := fiber.Wait(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if _, ok := rt.Get("todo_write"); !ok {
		t.Fatal("todo_write not registered after mount")
	}

	// Dispose: the tool must be gone.
	if err := fiber.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, ok := rt.Get("todo_write"); ok {
		t.Fatal("todo_write still registered after dispose")
	}
}
