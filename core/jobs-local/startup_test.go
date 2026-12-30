package jobs_local_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	local "go-harness/core/jobs-local"
	"gocordis/cordis"
)

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("job lifecycle blocked")
	}
	var zero T
	return zero
}

func TestStartupReservation(t *testing.T) {
	for _, mode := range []string{"kill", "owner", "close", "reject", "fast"} {
		t.Run(mode, func(t *testing.T) {
			ctx := cordis.New()
			agents := agent.NewRegistry(ctx)
			a, b := &ownerAgent{id: "a", ctx: ctx}, &ownerAgent{id: "b", ctx: ctx}
			agents.RegisterForTest(a.id, a)
			agents.RegisterForTest(b.id, b)
			r := local.NewLocalRegistry(ctx, agents, local.Config{MaxConcurrentJobsPerOwner: 1})
			r.AttachController("controller")
			entered := make(chan jobs.JobID, 1)
			release := make(chan struct{})
			result := make(chan error, 1)
			done := make(chan jobs.JobOutcome, 1)
			settled := make(chan jobs.JobSnapshot, 4)
			dropped := make(chan struct{}, 4)
			var calls atomic.Int32
			rejection := errors.New("starter rejected")
			r.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) {
				if s.OwnerSession == "a" {
					settled <- s
				}
			})
			r.OnJobsChanged(func(o jobs.AgentRef) {
				if o != nil && o.ID() == "a" && len(r.List(a)) == 0 {
					dropped <- struct{}{}
				}
			})
			spec := jobs.JobStart{Kind: "test", Label: "startup", Owner: a, Run: func(h jobs.JobHandle) jobs.JobHooks {
				h.Append("staged", "")
				h.UpdateProgress("pending")
				entered <- h.ID()
				<-release
				if mode == "reject" {
					return jobs.JobHooks{Err: rejection}
				}
				if mode == "fast" {
					done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
				}
				return jobs.JobHooks{Done: done, Cancel: func(reason string) {
					calls.Add(1)
					_, _ = r.Kill(h.ID(), a, "nested")
					if mode == "close" {
						r.Dispose()
						return
					}
					done <- jobs.JobOutcome{Status: jobs.JobStatusKilled, Detail: reason}
				}}
			}}
			go func() { _, err := r.Start(spec); result <- err }()
			id := receive(t, entered)
			if len(r.List(a)) != 0 {
				t.Fatal("reservation published")
			}
			if _, err := r.Kill(id, b, "wrong"); !errors.Is(err, jobs.ErrJobNotFound) {
				t.Fatal(err)
			}
			quick := jobs.JobStart{Kind: "test", Label: "quick", Owner: a, Run: func(jobs.JobHandle) jobs.JobHooks {
				ch := make(chan jobs.JobOutcome, 1)
				ch <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
				return jobs.JobHooks{Done: ch}
			}}
			if _, err := r.Start(quick); err == nil || !strings.Contains(err.Error(), "limit") {
				t.Fatalf("slot not reserved: %v", err)
			}
			quick.Owner = b
			other, err := r.Start(quick)
			if err != nil || other == id {
				t.Fatal(other, err)
			}
			if s, err := r.Wait(other, &jobs.WaitOption{TimeoutMs: 2000}, b); err != nil || s.Status != jobs.JobStatusCompleted {
				t.Fatal(s, err)
			}
			if err := agents.Dispose(b.id); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "owner":
				if err := agents.Dispose(a.id); err != nil {
					t.Fatal(err)
				}
				cordis.Emit(ctx, agent.AgentDisposed, agent.DisposedPayload{AgentID: a.id})
			case "kill":
				for _, reason := range []string{"first", "second"} {
					if v, err := r.Kill(id, a, reason); v != "requested" || err != nil {
						t.Fatal(v, err)
					}
				}
			case "close":
				r.Dispose()
				r.Dispose()
			}
			close(release)
			err = receive(t, result)
			if mode == "reject" {
				if !errors.Is(err, rejection) || len(r.List(a)) != 0 {
					t.Fatal(err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if mode == "close" {
					s, err := r.Get(id, a)
					if err != nil || s.Status != jobs.JobStatusKilled || calls.Load() != 1 {
						t.Fatal(s, err, calls.Load())
					}
					if _, err := r.Start(quick); err == nil || !strings.Contains(err.Error(), "disposed") {
						t.Fatal(err)
					}
					return
				}
				s := receive(t, settled)
				if s.ID != id || s.OutputTotal != 6 || s.Progress != "" {
					t.Fatal(s)
				}
				if mode == "fast" {
					if s.Status != jobs.JobStatusCompleted || calls.Load() != 0 {
						t.Fatal(s)
					}
				} else {
					if s.Status != jobs.JobStatusKilled || calls.Load() != 1 {
						t.Fatal(s, calls.Load())
					}
					if mode == "owner" {
						receive(t, dropped)
						if s.SettleCause != "teardown" || len(r.List(a)) != 0 {
							t.Fatal(s)
						}
						return
					}
					if s.SettleCause != "kill" || s.Detail != "first; first" {
						t.Fatal(s)
					}
				}
			}
			quick.Owner = a
			next, err := r.Start(quick)
			if err != nil || next == id || next == other {
				t.Fatal(next, err)
			}
			if s := receive(t, settled); s.ID != next || s.Status != jobs.JobStatusCompleted {
				t.Fatal(s)
			}
			r.Dispose()
		})
	}
}

func TestStartupConcurrentSettlement(t *testing.T) {
	r := local.NewLocalRegistry(nil, nil, local.Config{})
	r.AttachController("test")
	const count = 8
	release := make(chan struct{})
	events := make(chan jobs.JobID, count*2)
	r.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) { events <- s.ID })
	ids := map[jobs.JobID]bool{}
	for range count {
		id, err := r.Start(jobs.JobStart{Kind: "test", Label: "batch", Run: func(jobs.JobHandle) jobs.JobHooks {
			ch := make(chan jobs.JobOutcome, 1)
			go func() { <-release; ch <- jobs.JobOutcome{Status: jobs.JobStatusCompleted} }()
			return jobs.JobHooks{Done: ch}
		}})
		if err != nil || ids[id] {
			t.Fatal(id, err)
		}
		ids[id] = true
	}
	close(release)
	for range count {
		id := receive(t, events)
		if !ids[id] {
			t.Fatal("duplicate or unknown settlement", id)
		}
		delete(ids, id)
		if err := r.Remove(id, nil); err != nil {
			t.Fatal(err)
		}
	}
	r.Dispose()
	if len(events) != 0 || len(r.List(nil)) != 0 {
		t.Fatal("stale jobs or duplicate settlements")
	}
}

// The bubble cannot finish if either the pump or observer survives a
// forced settlement. Deliberately leave Done open even after cancellation.
func TestStartupDisposeReclaimsWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := local.NewLocalRegistry(nil, nil, local.Config{})
		r.AttachController("controller")
		var reads, cancels, terminals atomic.Int32
		r.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) {
			terminals.Add(1)
			r.Dispose()
		})
		_, err := r.Start(jobs.JobStart{Kind: "test", Label: "pump", Output: []jobs.JobOutputSource{{Read: func(int64) jobs.SourceRead {
			reads.Add(1)
			return jobs.SourceRead{}
		}}}, Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: make(chan jobs.JobOutcome), Cancel: func(string) { cancels.Add(1); r.Dispose() }}
		}})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if reads.Load() == 0 {
			t.Fatal("pump did not start")
		}
		r.Dispose()
		synctest.Wait()
		if cancels.Load() != 1 || terminals.Load() != 1 {
			t.Fatal(cancels.Load(), terminals.Load())
		}
	})
}
