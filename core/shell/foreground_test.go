package shell

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
	"go-harness/core/tools"
)

// Keep the shell registration and real registry, replacing only the process.
// The test drives Done independently of the synchronous Kill hook.
type controlledRegistry struct {
	jobs.JobRegistry
	done      chan jobs.JobOutcome
	cancel    func(string)
	afterRead func()
}

func (r controlledRegistry) Start(spec jobs.JobStart) (jobs.JobID, error) {
	spec.Output = nil
	spec.Run = func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: r.done, Cancel: r.cancel} }
	return r.JobRegistry.Start(spec)
}

func (r controlledRegistry) Read(id jobs.JobID, owner jobs.AgentRef) (jobs.JobRead, error) {
	read, err := r.JobRegistry.Read(id, owner)
	if r.afterRead != nil {
		r.afterRead()
	}
	return read, err
}

func TestForegroundSettlement(t *testing.T) {
	for _, when := range []string{"before-wait", "settle-at-promotion", "cancel-at-promotion", "failed-start", "inside-kill", "second-wait", "natural-at-stop", "before-spawn", "preparation-timeout", "late", "promoted", "background"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
				defer reg.Dispose()
				defer reg.AttachController("test")()
				settled := make(chan struct{})
				var events []jobs.JobSnapshot
				defer reg.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) { events = append(events, s); close(settled) })()
				done := make(chan jobs.JobOutcome, 1)
				killed := false
				r := controlledRegistry{JobRegistry: reg, done: done, cancel: func(string) {
					killed = true
					if when == "cancel-at-promotion" || when == "inside-kill" || when == "before-spawn" || when == "preparation-timeout" {
						done <- jobs.JobOutcome{Status: jobs.JobStatusKilled}
						<-settled
					}
				}}
				tool := new(shellTool)
				rc := tools.RunContext{AgentID: "A"}
				bg := when == "background"
				started, err := tool.startJob(r, nil, shellCall{Command: "controlled", RunInBackground: bg}, rc, nil, RunOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if when != "failed-start" && when != "before-spawn" && when != "preparation-timeout" {
					ch := make(chan struct{})
					close(ch)
					started.proc = &Process{done: ch}
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				complete := jobs.JobOutcome{Status: jobs.JobStatusCompleted}
				switch when {
				case "settle-at-promotion":
					r.afterRead = func() { done <- complete; <-settled }
				case "cancel-at-promotion":
					r.afterRead = cancel
				case "failed-start":
					done <- jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: "start failed"}
					<-settled
				case "before-wait":
					done <- complete
					synctest.Wait()
				}
				var result any
				var waitErr error
				if !bg {
					go func() { result, waitErr = tool.waitOnJob(ctx, r, started, rc, time.Second) }()
					synctest.Wait()
				}
				switch when {
				case "before-wait", "failed-start":
				case "settle-at-promotion", "cancel-at-promotion":
					time.Sleep(2 * time.Second)
				case "promoted", "background":
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if !bg && result.(map[string]any)["kind"] != "promoted" {
						t.Fatal(result)
					}
					done <- complete
				case "natural-at-stop":
					done <- complete
					cancel()
				case "preparation-timeout":
					time.Sleep(2 * time.Second)
				default:
					cancel()
					synctest.Wait()
					if when == "late" {
						time.Sleep(2 * time.Second)
						synctest.Wait()
					}
					if when == "second-wait" || when == "late" {
						done <- jobs.JobOutcome{Status: jobs.JobStatusKilled}
					}
				}
				synctest.Wait()
				if len(events) != 1 {
					t.Fatalf("events: %+v", events)
				}
				s := events[0]
				t.Logf("cause=%s status=%s awaited=%v reported=%v kill=%v err=%v", s.SettleCause, s.Status, s.Awaited, s.Reported, killed, waitErr)
				if bg || when == "promoted" {
					if s.Reported || s.Awaited || killed {
						t.Fatal("lost background notice")
					}
					return
				}
				if !s.Reported {
					t.Error("foreground settlement exposed to completion listener")
				}
				if when == "second-wait" && !s.Awaited {
					t.Error("missing live waiter")
				}
				if when == "inside-kill" && s.Awaited {
					t.Error("expected a gap between waits")
				}
				switch when {
				case "failed-start":
					if waitErr == nil || waitErr.Error() != "start failed" {
						t.Fatal(waitErr)
					}
				case "before-wait", "settle-at-promotion":
					if waitErr != nil || result.(map[string]any)["kind"] != "foreground" || killed {
						t.Fatal(result, waitErr)
					}
				case "preparation-timeout":
					if !killed || waitErr != nil || result.(map[string]any)["timedOut"] != true {
						t.Fatal(result, waitErr)
					}
				case "natural-at-stop":
					if s.Status != jobs.JobStatusCompleted {
						t.Fatal(s)
					}
				default:
					if !killed || waitErr != context.Canceled {
						t.Error("expected caller cancellation")
					}
				}
				if len(reg.List(started.owner)) != 0 {
					t.Error("foreground record retained")
				}
			})
		})
	}
}
