package bashsandbox_test

import (
	"context"
	"strings"
	"testing"
	"time"

	jobs "go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// newJobsBashHarness is newBashHarness plus a live jobs registry (dsh
// tool-bash registers every call as a job while ctx.jobs is composed).
func newJobsBashHarness(t *testing.T) (*tools.ToolRuntime, *jobs_local.LocalJobRegistry) {
	t.Helper()
	ctx, rt, _ := newBashHarness(t, nil)
	reg := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{PumpPollMs: 10})
	t.Cleanup(reg.AttachController("test"))
	t.Cleanup(reg.Dispose)
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	return rt, reg
}

func runBash(t *testing.T, rt *tools.ToolRuntime, args string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      "bash",
		Arguments: losslessjson.MustUnmarshal([]byte(args)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("bash failed: %+v", res)
	}
	return res
}

type agentRef string

func (a agentRef) ID() string { return string(a) }

// TestBashJob_ForegroundLeavesNoRecord: a foreground call that settles
// inside its wait returns the foreground result and removes its job —
// the model never saw the id.
func TestBashJob_ForegroundLeavesNoRecord(t *testing.T) {
	rt, reg := newJobsBashHarness(t)
	res := runBash(t, rt, `{"command":"echo fg-ok; exit 4","description":"Echo"}`)
	val, _ := res.Value.(map[string]any)
	if val["kind"] != "foreground" || !strings.Contains(res.Content[0].Text, "fg-ok") ||
		!strings.HasSuffix(res.Content[0].Text, "[exit code: 4]") {
		t.Fatalf("foreground = %v / %q", val, res.Content[0].Text)
	}
	if left := reg.List(agentRef("agent_1")); len(left) != 0 {
		t.Fatalf("settled foreground job must be removed; left %+v", left)
	}
}

// TestBashJob_TimeoutPromotesToBackground: a foreground command that
// outlives its timeout keeps running as a job; the result carries the
// output so far and job_output continues after it.
func TestBashJob_TimeoutPromotesToBackground(t *testing.T) {
	rt, reg := newJobsBashHarness(t)
	res := runBash(t, rt, `{"command":"echo early; sleep 2; echo late","description":"Slow","timeoutMs":700}`)
	val, _ := res.Value.(map[string]any)
	if val["kind"] != "promoted" {
		t.Fatalf("value = %v", val)
	}
	text := res.Content[0].Text
	if !strings.Contains(text, "early") || !strings.Contains(text, "[still running after 700ms; moved to background job bash-1]") {
		t.Fatalf("promoted render = %q", text)
	}
	id := jobs.JobID(val["jobId"].(string))
	snap, err := reg.Wait(id, &jobs.WaitOption{TimeoutMs: 10000}, agentRef("agent_1"))
	if err != nil || snap.Status != jobs.JobStatusCompleted || snap.Detail != "exit code: 0" {
		t.Fatalf("settled = %+v, %v", snap, err)
	}
	read, _ := reg.Read(id, agentRef("agent_1"))
	if strings.Contains(read.Text, "early") || !strings.Contains(read.Text, "late") {
		t.Fatalf("job_output must continue after the promoted result: %q", read.Text)
	}
}

// TestBashJob_RunInBackground: run_in_background returns the id at once;
// the job's stdout/stderr land in the ring on their channels.
func TestBashJob_RunInBackground(t *testing.T) {
	rt, reg := newJobsBashHarness(t)
	start := time.Now()
	res := runBash(t, rt, `{"command":"sleep 0.3; echo out; echo err 1>&2","description":"Bg","run_in_background":true}`)
	if time.Since(start) > 2*time.Second {
		t.Fatal("run_in_background blocked on the command")
	}
	val, _ := res.Value.(map[string]any)
	if val["kind"] != "background" || res.Content[0].Text != "started background job bash-1" {
		t.Fatalf("background = %v / %q", val, res.Content[0].Text)
	}
	id := jobs.JobID("bash-1")
	if _, err := reg.Wait(id, &jobs.WaitOption{TimeoutMs: 10000}, agentRef("agent_1")); err != nil {
		t.Fatal(err)
	}
	obs, _ := reg.ReadAt(id, 0, agentRef("agent_1"))
	channels := map[string]string{}
	for _, c := range obs.Chunks {
		channels[c.Channel] += c.Text
	}
	if !strings.Contains(channels["stdout"], "out") || !strings.Contains(channels["stderr"], "err") {
		t.Fatalf("ring chunks = %+v", obs.Chunks)
	}
}

// TestBashJob_OutsideKillReportsStopped: a human's kill of the job a
// foreground call waits on ends the call with the kill reason.
func TestBashJob_OutsideKillReportsStopped(t *testing.T) {
	rt, reg := newJobsBashHarness(t)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if list := reg.List(agentRef("agent_1")); len(list) == 1 {
				time.Sleep(200 * time.Millisecond)
				_, _ = reg.Kill(list[0].ID, agentRef("agent_1"), "cancelled by the user") //nolint:misspell // dsh wire reason
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	res := runBash(t, rt, `{"command":"sleep 5","description":"Sleep","timeoutMs":8000}`)
	if !strings.Contains(res.Content[0].Text, "[stopped: cancelled by the user]") { //nolint:misspell // dsh wire reason
		t.Fatalf("stopped render = %q", res.Content[0].Text)
	}
}
