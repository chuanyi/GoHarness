package jobs_local_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	jobs "go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
)

// growingSource is a non-consuming offset reader over a growing buffer
// (the shape a shell process's observed stream exposes).
type growingSource struct {
	mu  sync.Mutex
	buf string
}

func (g *growingSource) write(s string) {
	g.mu.Lock()
	g.buf += s
	g.mu.Unlock()
}

func (g *growingSource) read(from int64) jobs.SourceRead {
	g.mu.Lock()
	defer g.mu.Unlock()
	if from >= int64(len(g.buf)) {
		return jobs.SourceRead{Next: from}
	}
	return jobs.SourceRead{Text: g.buf[from:], Next: int64(len(g.buf))}
}

func startSourced(t *testing.T, r *jobs_local.LocalJobRegistry, sources []jobs.JobOutputSource) (jobs.JobID, chan jobs.JobOutcome) {
	t.Helper()
	done := make(chan jobs.JobOutcome, 1)
	id, err := r.Start(jobs.JobStart{
		Kind:   jobs.JobKindBash,
		Label:  "echo",
		Output: sources,
		Run:    func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: done, Cancel: func(string) {}} },
	})
	if err != nil {
		t.Fatal(err)
	}
	return id, done
}

// TestRing_ModelCursorAndObserverAreIndependent: the model's consuming
// Read and an observer's ReadAt see the same bytes and never disturb
// each other (dsh 0.1.7 jobs contract).
func TestRing_ModelCursorAndObserverAreIndependent(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{PumpPollMs: 5})
	defer r.AttachController("t")()
	out, errs := &growingSource{}, &growingSource{}
	id, done := startSourced(t, r, []jobs.JobOutputSource{
		{Channel: jobs.ChannelStdout, Read: out.read},
		{Channel: jobs.ChannelStderr, Read: errs.read},
	})
	out.write("hello\n")
	waitFor(t, func() bool { s, _ := r.Get(id, nil); return s.OutputTotal == 6 })

	obs, err := r.ReadAt(id, 0, nil)
	if err != nil || len(obs.Chunks) != 1 || obs.Chunks[0].Text != "hello\n" || obs.Next != 6 {
		t.Fatalf("ReadAt = %+v, %v", obs, err)
	}
	read, _ := r.Read(id, nil)
	if read.Text != "hello\n" {
		t.Fatalf("first model read = %q", read.Text)
	}
	if again, _ := r.Read(id, nil); again.Text != "" {
		t.Fatalf("second model read re-delivered %q", again.Text)
	}
	// The observer still reads from 0 after the model consumed.
	if obs2, _ := r.ReadAt(id, 0, nil); len(obs2.Chunks) != 1 {
		t.Fatalf("observer lost bytes after model read: %+v", obs2)
	}

	out.write("world\n")
	errs.write("oops\n")
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted, Detail: "exit code: 0"}
	snap, _ := r.Wait(id, &jobs.WaitOption{TimeoutMs: 2000}, nil)
	if snap.Status != jobs.JobStatusCompleted {
		t.Fatalf("status = %s", snap.Status)
	}
	// Final drain landed before settlement.
	final, _ := r.Read(id, nil)
	if final.Text != "world\n[stderr]\noops\n" {
		t.Fatalf("final read = %q", final.Text)
	}
	if !final.Snapshot.Reported {
		t.Fatal("terminal model read must mark reported")
	}
}

// TestRing_LegacyReadOutputIsPumped: a consuming ReadOutput hook is
// pumped into the ring, so job/follow can observe it without stealing
// the model's bytes.
func TestRing_LegacyReadOutputIsPumped(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{PumpPollMs: 5})
	defer r.AttachController("t")()
	var mu sync.Mutex
	pending := "abc"
	done := make(chan jobs.JobOutcome, 1)
	id, err := r.Start(jobs.JobStart{Kind: jobs.JobKindPtySend, Label: "send", Run: func(jobs.JobHandle) jobs.JobHooks {
		return jobs.JobHooks{Done: done, ReadOutput: func() string {
			mu.Lock()
			defer mu.Unlock()
			s := pending
			pending = ""
			return s
		}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { s, _ := r.Get(id, nil); return s.OutputTotal == 3 })
	if obs, _ := r.ReadAt(id, 0, nil); len(obs.Chunks) != 1 || obs.Chunks[0].Text != "abc" {
		t.Fatalf("observer = %+v", obs)
	}
	if read, _ := r.Read(id, nil); read.Text != "abc" {
		t.Fatalf("model read = %q", read.Text)
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
}

// TestRing_RetentionIsLossy: appends past the live cap drop the oldest
// bytes; a reader below the retained window gets a lossy read and the
// model sees the dropped-output notice.
func TestRing_RetentionIsLossy(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{PumpPollMs: 5, RetainBytes: 8})
	defer r.AttachController("t")()
	src := &growingSource{}
	id, done := startSourced(t, r, []jobs.JobOutputSource{{Channel: jobs.ChannelStdout, Read: src.read}})
	src.write("0123456789")
	waitFor(t, func() bool { s, _ := r.Get(id, nil); return s.OutputTotal == 10 })
	obs, _ := r.ReadAt(id, 0, nil)
	if !obs.Lossy || obs.Chunks[0].At != 2 || obs.Chunks[0].Text != "23456789" {
		t.Fatalf("lossy read = %+v", obs)
	}
	read, _ := r.Read(id, nil)
	if !strings.Contains(read.Text, "[some output was dropped from memory; full output: (unavailable)]") {
		t.Fatalf("model read lacks drop notice: %q", read.Text)
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
}

// TestSettle_AwaitedAndKillReason: a settlement that releases a live
// Wait is reported awaited; a kill reason merges into the killed
// detail; an unawaited settlement is not.
func TestSettle_AwaitedAndKillReason(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	defer r.AttachController("t")()
	var settled []jobs.JobSnapshot
	var mu sync.Mutex
	defer r.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) { mu.Lock(); settled = append(settled, s); mu.Unlock() })()

	id, done := startSourced(t, r, nil)
	go func() { time.Sleep(20 * time.Millisecond); done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted} }()
	if s, err := r.Wait(id, &jobs.WaitOption{TimeoutMs: 2000}, nil); err != nil || !s.Awaited {
		t.Fatalf("wait = %+v, %v; want awaited", s, err)
	}

	id2, done2 := startSourced(t, r, nil)
	if outcome, _ := r.Kill(id2, nil, "cancelled by the user"); outcome != "requested" { //nolint:misspell // dsh wire reason
		t.Fatalf("kill outcome = %s", outcome)
	}
	if s, _ := r.Get(id2, nil); s.Status != jobs.JobStatusStopping {
		t.Fatalf("status after kill = %s", s.Status)
	}
	done2 <- jobs.JobOutcome{Status: jobs.JobStatusKilled, Detail: "signal: SIGTERM"}
	waitFor(t, func() bool { s, _ := r.Get(id2, nil); return s.Status == jobs.JobStatusKilled })
	s2, _ := r.Get(id2, nil)
	if s2.Detail != "signal: SIGTERM; cancelled by the user" || s2.Awaited || s2.Reported || s2.SettleCause != "kill" { //nolint:misspell // dsh wire reason
		t.Fatalf("killed snapshot = %+v", s2)
	}

	if err := r.Remove(id2, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(id2, nil); !errors.Is(err, jobs.ErrJobNotFound) {
		t.Fatalf("removed job still visible: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}
