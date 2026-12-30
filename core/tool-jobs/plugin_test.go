// Wire-shape + behavior tests for tool-jobs.
package tool_jobs_test

import (
	"strings"
	"testing"

	"gocordis/cordis"

	jobs "go-harness/core/jobs"
	jobslocal "go-harness/core/jobs-local"
	tool_jobs "go-harness/core/tool-jobs"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// TestLoaderNamePinned pins the cordis.yml entry / loader key.
func TestLoaderNamePinned(t *testing.T) {
	if tool_jobs.LoaderName != "tool-jobs" {
		t.Fatalf("LoaderName drift: %q", tool_jobs.LoaderName)
	}
}

// TestPublicShapeAndStatusLine verifies the wire-rendering helpers.
// dsh consumers parse the bracketed `[status: ...]` line; drift
// here breaks every job_output render and the wakeup notice.
func TestPublicShapeAndStatusLine(t *testing.T) {
	snap := jobs.JobSnapshot{
		ID:        jobs.JobID("subagent-1"),
		Kind:      jobs.JobKindSubagent,
		Label:     "test",
		Status:    jobs.JobStatusCompleted,
		StartedAt: 1000,
	}
	pub := tool_jobs.PublicJobFromSnapshot(snap)
	if pub.ID != jobs.JobID("subagent-1") {
		t.Fatalf("id drift: %q", pub.ID)
	}
	if pub.Status != jobs.JobStatusCompleted {
		t.Fatalf("status drift: %q", pub.Status)
	}

	// StatusLine shape: empty detail → `[status: <status>]`.
	if got := tool_jobs.StatusLine(pub); got != "[status: completed]" {
		t.Fatalf("StatusLine = %q", got)
	}

	// With detail → `[status: <status>, <detail>]`.
	pub.Detail = "ok"
	if got := tool_jobs.StatusLine(pub); got != "[status: completed, ok]" {
		t.Fatalf("StatusLine w/ detail = %q", got)
	}
}

// TestJobsListText verifies the dsh list-render format: each row is
// `<id> [<kind>] <status> — <label>`. Empty list returns the
// verbatim "(no background jobs)" marker.
func TestJobsListText(t *testing.T) {
	empty := tool_jobs.JobsListText(nil)
	if empty != "(no background jobs)" {
		t.Fatalf("empty JobsListText = %q", empty)
	}
	rows := []tool_jobs.PublicJobSnapshot{
		{ID: jobs.JobID("subagent-1"), Kind: jobs.JobKindSubagent, Status: jobs.JobStatusRunning, Label: "x"},
		{ID: jobs.JobID("bash-3"), Kind: jobs.JobKindBash, Status: jobs.JobStatusCompleted, Label: "y"},
	}
	got := tool_jobs.JobsListText(rows)
	want := "subagent-1 [subagent] running — x\nbash-3 [bash] completed — y"
	if got != want {
		t.Fatalf("JobsListText =\n  got  %q\n  want %q", got, want)
	}
}

// TestJobOutputBodyText_EmptyAndPresent: empty text → just the
// footer; non-empty → text + separator + footer.
func TestJobOutputBodyText_EmptyAndPresent(t *testing.T) {
	snap := jobs.JobSnapshot{ID: jobs.JobID("subagent-1"), Status: jobs.JobStatusCompleted}
	pub := tool_jobs.PublicJobFromSnapshot(snap)

	if got := tool_jobs.JobOutputBodyText("", pub); got != "(no new output)"+NL+"[status: completed]" {
		t.Fatalf("empty body = %q", got)
	}
	if got := tool_jobs.JobOutputBodyText("hello", pub); got != "hello"+NL+"[status: completed]" {
		t.Fatalf("present body = %q", got)
	}
	if got := tool_jobs.JobOutputBodyText("hello"+NL, pub); got != "hello"+NL+"[status: completed]" {
		t.Fatalf("newline-terminated body = %q", got)
	}
}

// TestCompletionSummary verifies the notice's collapsed-row one-liner
// and the notice text (dsh completionSummary / fitCompletionNotice).
func TestCompletionSummary(t *testing.T) {
	snap := jobs.JobSnapshot{
		ID:     jobs.JobID("subagent-1"),
		Kind:   jobs.JobKindSubagent,
		Label:  "compute pi",
		Status: jobs.JobStatusCompleted,
	}
	pub := tool_jobs.PublicJobFromSnapshot(snap)
	if got := tool_jobs.CompletionSummary(pub); got != "subagent compute pi [status: completed]" {
		t.Fatalf("summary = %q", got)
	}
	want := "background job subagent-1 (subagent: compute pi) finished [status: completed]. Read its output with job_output."
	if got := tool_jobs.CompletionNotice(pub, 0); got != want {
		t.Fatalf("notice = %q", got)
	}
	if got := tool_jobs.CompletionNotice(pub, 40); got != "background job subagent-1"+NL+"Done; job_output." {
		t.Fatalf("bounded notice = %q", got)
	}
}

// TestValidateConfig_RejectsInvertedTimeouts: waitTimeoutMs > maxWaitTimeoutMs
// fails the plugin (dsh invariant).
func TestValidateConfig_RejectsInvertedTimeouts(t *testing.T) {
	ctx := cordis.New()
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	f, err := ctx.Plugin(tool_jobs.Plugin(), map[string]any{
		"waitTimeoutMs":    60000,
		"maxWaitTimeoutMs": 30000,
	})
	if err != nil {
		t.Fatalf("Plugin: %v", err)
	}
	if f.Err() == nil {
		t.Fatal("expected inverted-timeouts error from fiber")
	}
	if !strings.Contains(f.Err().Error(), "waitTimeoutMs") || !strings.Contains(f.Err().Error(), "maxWaitTimeoutMs") {
		t.Fatalf("error %q should mention both fields", f.Err().Error())
	}
}

// TestPlugin_RegistersThreeTools verifies the three tools land on
// the runtime after Apply.
func TestPlugin_RegistersThreeTools(t *testing.T) {
	ctx := cordis.New()
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(tool_jobs.Plugin(), nil); err != nil {
		t.Fatalf("tool-jobs Plugin: %v", err)
	}
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	for _, name := range []string{"job_output", "job_list", "job_kill"} {
		if _, ok := toolls.Get(name); !ok {
			t.Fatalf("tool %q not registered", name)
		}
	}
}

// TestPlugin_AttachesController: tool-jobs Apply attaches "tool-jobs"
// so subsequent jobs.Start succeeds without an external caller.
func TestPlugin_AttachesController(t *testing.T) {
	ctx := cordis.New()
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(tool_jobs.Plugin(), nil); err != nil {
		t.Fatalf("tool-jobs Plugin: %v", err)
	}

	done := make(chan jobs.JobOutcome, 1)
	id, err := reg.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "controller-test",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: done}
		},
	})
	if err != nil {
		t.Fatalf("Start should succeed after tool-jobs attached controller; got %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty job id")
	}
}

// TestJobListTool_RendersEmpty: job_list with no jobs renders the
// "(no background jobs)" marker.
func TestJobListTool_RendersEmpty(t *testing.T) {
	ctx := cordis.New()
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(tool_jobs.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	def, ok := toolls.Get("job_list")
	if !ok {
		t.Fatal("job_list not registered")
	}
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID:    "l1",
		Name:      "job_list",
		Arguments: nil,
		AgentID:   "",
		Signal:    nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) == 0 {
		t.Fatal("no render content")
	}
	if res.Content[0].Text != "(no background jobs)" {
		t.Fatalf("render = %q", res.Content[0].Text)
	}
	_ = def
}

// TestJobTools_UnknownIDNamesTheJob: an id that names no visible job —
// e.g. a subagent session id passed where a job id belongs — fails with
// dsh's "unknown job <id>", not a Go-only id-shape complaint.
func TestJobTools_UnknownIDNamesTheJob(t *testing.T) {
	ctx := cordis.New()
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(tool_jobs.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	const id = "a392bedd-083c-4949-9f0c-e1bfe5878eab"
	for _, call := range []struct{ name, args string }{
		{"job_output", `{"job_id":"` + id + `"}`},
		{"job_output", `{"job_id":"` + id + `","wait":true,"timeout_ms":10}`},
	} {
		def, _ := toolls.Get(call.name)
		res, err := toolls.ExecuteDef(def, tools.ExecutionInput{
			CallID: "u1", Name: call.name, Arguments: losslessjson.MustUnmarshal([]byte(call.args)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Error, "unknown job "+id) || strings.Contains(res.Error, "must match") {
			t.Fatalf("%s %s: error = %q", call.name, call.args, res.Error)
		}
	}
	if _, err := reg.Kill(jobs.JobID(id), nil, ""); err == nil || !strings.Contains(err.Error(), "unknown job "+id) {
		t.Fatalf("Kill error = %v", err)
	}
}

// NL keeps the expected strings above readable.
const NL = "\n"
