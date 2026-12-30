package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/storage"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// fakeHome satisfies the storage plugin's homeProvider.
type fakeHome struct{ dir string }

func (h fakeHome) DirPath() string { return h.dir }

// mountStorage mounts the storage plugin onto ctx with the given directory.
func mountStorage(t *testing.T, ctx *cordis.Context, dir string) {
	t.Helper()
	if _, err := ctx.Provide("home", fakeHome{dir: filepath.Dir(dir)}, nil); err != nil {
		t.Fatal(err)
	}
	fiber, err := ctx.Plugin(storage.Plugin(), map[string]any{"dir": dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := fiber.Wait(); err != nil {
		t.Fatal(err)
	}
}

func newTestRuntime(t *testing.T) (*cordis.Context, *ToolRuntime) {
	t.Helper()
	ctx := cordis.New()
	return ctx, NewRuntime(ctx)
}

func TestRegisterAndListOrder(t *testing.T) {
	ctx, rt := newTestRuntime(t)
	_, err := rt.Register(&ToolDefinition{Name: "b", Description: "B", Parameters: map[string]any{"type": "object"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = rt.Register(&ToolDefinition{Name: "a", Description: "A", Parameters: map[string]any{"type": "object"}})
	if err != nil {
		t.Fatal(err)
	}
	schemas := rt.List()
	if len(schemas) != 2 || schemas[0].Name != "b" || schemas[1].Name != "a" {
		t.Fatalf("schemas: %+v", schemas)
	}
	if _, ok := ctx.Get("tools"); ok {
		t.Fatal("service must be provided by the plugin, not NewRuntime")
	}
}

func TestExecutePipelineOrderAndBodyRuns(t *testing.T) {
	ctx, rt := newTestRuntime(t)
	var order []string
	// Pre/execute/post are waterfalls: record inside a listener that calls
	// next; the result event is an emit.
	if _, err := cordis.OnWaterfall(ctx, PreExecuteEvent, func(req *PreExecuteRequest, next func() (any, error)) (any, error) {
		order = append(order, "pre")
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, ExecuteEvent, func(req *ExecuteRequest, next func() (any, error)) (any, error) {
		order = append(order, "execute")
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, PostExecuteEvent, func(req *PostExecuteRequest, next func() (any, error)) (any, error) {
		order = append(order, "post")
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = cordis.On(ctx, ResultEvent, func(ResultPayload) { order = append(order, "result") })

	ran := false
	_, err := rt.Register(&ToolDefinition{
		Name:            "echo",
		Description:     "echo",
		Parameters:      map[string]any{"type": "object"},
		ConcurrencySafe: true,
		Execute: func(_ context.Context, args losslessjson.Value, _ RunContext) (losslessjson.Value, error) {
			ran = true
			return args, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := rt.Execute(ExecutionInput{
		CallID:    "c1",
		Name:      "echo",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"x":1}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ran || res.IsError {
		t.Fatalf("body not run: %+v", res)
	}
	want := "pre,execute,post,result"
	if strings.Join(order, ",") != want {
		t.Fatalf("pipeline order = %v, want %s", order, want)
	}
}

func TestPreExecuteDenySkipsBody(t *testing.T) {
	ctx, rt := newTestRuntime(t)
	if _, err := cordis.OnWaterfall(ctx, PreExecuteEvent, func(req *PreExecuteRequest, next func() (any, error)) (any, error) {
		req.Decision = DecisionDeny
		req.Reason = "policy"
		return nil, nil // veto: do not call next
	}); err != nil {
		t.Fatal(err)
	}
	ran := false
	_, err := rt.Register(&ToolDefinition{
		Name:        "x",
		Description: "x",
		Parameters:  map[string]any{"type": "object"},
		Execute: func(context.Context, losslessjson.Value, RunContext) (losslessjson.Value, error) {
			ran = true
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(ExecutionInput{CallID: "c1", Name: "x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("body ran despite deny")
	}
	if !res.IsError || !strings.Contains(res.Error, "policy") {
		t.Fatalf("deny result: %+v", res)
	}
}

func TestExecuteWaterfallCanReplaceBody(t *testing.T) {
	ctx, rt := newTestRuntime(t)
	if _, err := cordis.OnWaterfall(ctx, ExecuteEvent, func(req *ExecuteRequest, next func() (any, error)) (any, error) {
		req.RunBody = false
		req.Result = &ExecutionResult{
			CallID:  req.Input.CallID,
			Name:    req.Input.Name,
			Value:   map[string]any{"replaced": true},
			Content: []llm.ContentBlock{llm.NewTextBlock("替换结果")},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	ran := false
	_, err := rt.Register(&ToolDefinition{
		Name:        "x",
		Description: "x",
		Parameters:  map[string]any{"type": "object"},
		Execute: func(context.Context, losslessjson.Value, RunContext) (losslessjson.Value, error) {
			ran = true
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(ExecutionInput{CallID: "c1", Name: "x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if ran || res.Value.(map[string]any)["replaced"] != true {
		t.Fatalf("replacement failed: %+v", res)
	}
}

func TestUnknownTool(t *testing.T) {
	_, rt := newTestRuntime(t)
	res, err := rt.Execute(ExecutionInput{CallID: "c1", Name: "nope", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Error, "UNKNOWN_TOOL") {
		t.Fatalf("unknown tool result: %+v", res)
	}
}

func TestApprovalGateDenySkipsBody(t *testing.T) {
	_, rt := newTestRuntime(t)
	rt.SetApprovalHook(func(input ExecutionInput, def *ToolDefinition) (bool, string, error) {
		return false, "denied-by-policy", nil
	})
	ran := false
	_, err := rt.Register(&ToolDefinition{
		Name:             "danger",
		Description:      "danger",
		Parameters:       map[string]any{"type": "object"},
		RequiresApproval: true,
		Execute: func(context.Context, losslessjson.Value, RunContext) (losslessjson.Value, error) {
			ran = true
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(ExecutionInput{CallID: "c1", Name: "danger", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("body ran despite approval denial")
	}
	if !res.IsError || !strings.Contains(res.Error, "denied-by-policy") {
		t.Fatalf("denied result: %+v", res)
	}
}

func TestApprovalGateAllowRunsBody(t *testing.T) {
	_, rt := newTestRuntime(t)
	rt.SetApprovalHook(func(input ExecutionInput, def *ToolDefinition) (bool, string, error) {
		return true, "", nil
	})
	ran := false
	_, err := rt.Register(&ToolDefinition{
		Name:             "danger",
		Description:      "danger",
		Parameters:       map[string]any{"type": "object"},
		RequiresApproval: true,
		Execute: func(context.Context, losslessjson.Value, RunContext) (losslessjson.Value, error) {
			ran = true
			return map[string]any{"ok": true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(ExecutionInput{CallID: "c1", Name: "danger", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !ran || res.IsError {
		t.Fatalf("body should run when approved: %+v", res)
	}
}

func TestTodoStatePersistsAcrossRuntimes(t *testing.T) {
	// moved to core/todo — see core/todo/state_test.go
}

func TestTodoPerAgentIsolation(t *testing.T) {
	// moved to core/todo — see core/todo/state_test.go
}

func TestTodoRejectsNonAgentCaller(t *testing.T) {
	// moved to core/todo — see core/todo/tools_test.go
}

func TestTodoTools(t *testing.T) {
	// moved to core/todo — see core/todo/tools_test.go
}

// TestPreRunHookRunsBeforeBody: pre-run observers run in registration order
// right before the body (outside the scheduler lock), not for denied
// calls, and stop after their disposer runs.
func TestPreRunHookRunsBeforeBody(t *testing.T) {
	ctx := cordis.New()
	rt := NewRuntime(ctx)
	var trace []string
	if _, err := rt.Register(&ToolDefinition{
		Name:       "probe",
		Parameters: losslessjson.MustUnmarshal([]byte(`{"type":"object"}`)),
		Execute: func(context.Context, losslessjson.Value, RunContext) (losslessjson.Value, error) {
			trace = append(trace, "body")
			return map[string]any{}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	first := rt.AddPreRunHook(func(in ExecutionInput) { trace = append(trace, "a:"+in.CallID) })
	rt.AddPreRunHook(func(in ExecutionInput) { trace = append(trace, "b:"+in.CallID) })
	if _, err := rt.Execute(ExecutionInput{CallID: "1", Name: "probe"}); err != nil {
		t.Fatal(err)
	}
	first()
	if _, err := cordis.OnWaterfall(ctx, PreExecuteEvent, func(req *PreExecuteRequest, next func() (any, error)) (any, error) {
		if req.Input.CallID == "3" {
			req.Decision = DecisionDeny
			return nil, nil
		}
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Execute(ExecutionInput{CallID: "2", Name: "probe"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Execute(ExecutionInput{CallID: "3", Name: "probe"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(trace, ","); got != "a:1,b:1,body,b:2,body" {
		t.Fatalf("trace = %s", got)
	}
}
