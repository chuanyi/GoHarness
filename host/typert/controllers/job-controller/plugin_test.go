package jobcontroller

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"go-harness/core/jobs"
	jobslocal "go-harness/core/jobs-local"
	gateway "go-harness/host/typert/gateway"
	"go-harness/util/wire"
)

// producer is a controllable job: output grows via emit, settle ends it.
type producer struct {
	mu     sync.Mutex
	out    strings.Builder
	done   chan jobs.JobOutcome
	reason chan string
}

func newProducer() *producer {
	return &producer{done: make(chan jobs.JobOutcome, 1), reason: make(chan string, 1)}
}

func (p *producer) emit(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.out.WriteString(s)
}

func (p *producer) hooks(jobs.JobHandle) jobs.JobHooks {
	return jobs.JobHooks{
		Done:   p.done,
		Cancel: func(r string) { p.reason <- r },
	}
}

// source is the producer's non-consuming offset reader (the shape a
// shell process's observed stdout exposes).
func (p *producer) source() jobs.JobOutputSource {
	return jobs.JobOutputSource{Channel: jobs.ChannelStdout, Read: func(from int64) jobs.SourceRead {
		p.mu.Lock()
		defer p.mu.Unlock()
		s := p.out.String()
		if from >= int64(len(s)) {
			return jobs.SourceRead{Next: from}
		}
		return jobs.SourceRead{Text: s[from:], Next: int64(len(s))}
	}}
}

func newHarness(t *testing.T) (*Controller, *jobslocal.LocalJobRegistry) {
	t.Helper()
	r := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{PumpPollMs: 5})
	t.Cleanup(r.AttachController("test"))
	return &Controller{jobs: r, flushMs: 5, maxFrameBytes: defaultMaxFrameBytes}, r
}

func start(t *testing.T, r *jobslocal.LocalJobRegistry, owner string, p *producer) jobs.JobID {
	t.Helper()
	spec := jobs.JobStart{Kind: jobs.JobKindBash, Label: "echo", Output: []jobs.JobOutputSource{p.source()}, Run: p.hooks}
	if owner != "" {
		spec.Owner = sessionRef(owner)
	}
	id, err := r.Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// runStream drives a StreamHandlerE in the background and collects frames.
type streamRun struct {
	mu     sync.Mutex
	frames []map[string]any
	abort  chan struct{}
	done   chan *gateway.RpcError
}

func runStream(h func(json.RawMessage, <-chan struct{}, func(any) error) *gateway.RpcError, payload string) *streamRun {
	s := &streamRun{abort: make(chan struct{}), done: make(chan *gateway.RpcError, 1)}
	go func() {
		s.done <- h(json.RawMessage(payload), s.abort, func(v any) error {
			var m map[string]any
			_ = json.Unmarshal(gateway.EncodeValue(v), &m)
			s.mu.Lock()
			s.frames = append(s.frames, m)
			s.mu.Unlock()
			return nil
		})
	}()
	return s
}

func (s *streamRun) waitFor(t *testing.T, pred func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		got := append([]map[string]any(nil), s.frames...)
		s.mu.Unlock()
		if pred(got) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("timed out; frames = %v", s.frames)
	return nil
}

func rowIDs(frame map[string]any) []string {
	var ids []string
	rows, _ := frame["jobs"].([]any)
	for _, r := range rows {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	return ids
}

func TestList_OwnAndUnownedRowsThenRefreshOnSettle(t *testing.T) {
	c, r := newHarness(t)
	mine, other, shared := newProducer(), newProducer(), newProducer()
	mineID := start(t, r, "s1", mine)
	start(t, r, "s2", other)
	sharedID := start(t, r, "", shared)

	s := runStream(c.serveList, `{"args":{"request":{"sessionId":"s1"}}}`)
	defer close(s.abort)
	first := s.waitFor(t, func(f []map[string]any) bool { return len(f) >= 1 })[0]
	if first["type"] != "rows" {
		t.Fatalf("first frame = %v", first)
	}
	ids := strings.Join(rowIDs(first), ",")
	if !strings.Contains(ids, string(mineID)) || !strings.Contains(ids, string(sharedID)) || len(rowIDs(first)) != 2 {
		t.Fatalf("s1 rows = %s, want its own job + the unowned one", ids)
	}

	mine.done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	s.waitFor(t, func(f []map[string]any) bool {
		for _, fr := range f[1:] {
			for _, row := range fr["jobs"].([]any) {
				m := row.(map[string]any)
				if m["id"] == string(mineID) && m["status"] == "completed" && m["owner"] == "s1" {
					return true
				}
			}
		}
		return false
	})
}

func TestFollow_OutputThenStatusThenEnd_NonConsuming(t *testing.T) {
	c, r := newHarness(t)
	p := newProducer()
	p.emit("hello")
	id := start(t, r, "s1", p)

	s := runStream(c.serveFollow, `{"args":{"request":{"sessionId":"s1","jobId":"`+string(id)+`"}}}`)
	s.waitFor(t, func(f []map[string]any) bool { return len(f) >= 2 })
	p.emit(" world")
	s.waitFor(t, func(f []map[string]any) bool { return len(f) >= 3 })
	p.done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}

	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("follow ended with error %+v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow did not end after the job settled")
	}
	f := s.frames
	if f[0]["type"] != "opened" || f[0]["from"] != float64(0) {
		t.Fatalf("opened frame = %v", f[0])
	}
	var text strings.Builder
	next := float64(0)
	for _, fr := range f[1 : len(f)-1] {
		if fr["type"] != "output" {
			t.Fatalf("middle frame = %v", fr)
		}
		for _, ch := range fr["chunks"].([]any) {
			m := ch.(map[string]any)
			if m["at"] != next {
				t.Fatalf("chunk at = %v, want %v", m["at"], next)
			}
			text.WriteString(m["text"].(string))
			next += float64(len(m["text"].(string)))
		}
		if fr["next"] != next {
			t.Fatalf("frame next = %v, want %v", fr["next"], next)
		}
	}
	if text.String() != "hello world" {
		t.Fatalf("followed output = %q", text.String())
	}
	last := f[len(f)-1]
	if last["type"] != "status" || last["job"].(map[string]any)["status"] != "completed" {
		t.Fatalf("last frame = %v, want completed status", last)
	}
	// Human observation must not consume the model-facing notice.
	snap, _ := r.Get(id, sessionRef("s1"))
	if snap.Reported {
		t.Fatal("job/follow marked the job reported")
	}
}

func TestFollow_InvisibleJobIsNotFound(t *testing.T) {
	c, r := newHarness(t)
	id := start(t, r, "s1", newProducer())
	s := runStream(c.serveFollow, `{"args":{"request":{"sessionId":"s2","jobId":"`+string(id)+`"}}}`)
	if err := <-s.done; err == nil || err.Code != "job/not-found" {
		t.Fatalf("err = %+v, want job/not-found", err)
	}
}

func TestKill_VisibleRequestedInvisibleNotFound(t *testing.T) {
	c, r := newHarness(t)
	p := newProducer()
	id := start(t, r, "s1", p)

	if _, err := c.handleKill(nil, jobKillReq{SessionID: "s2", JobID: string(id)}); err == nil || err.Code != "job/not-found" {
		t.Fatalf("kill from another session: err = %+v, want job/not-found", err)
	}
	v, err := c.handleKill(nil, jobKillReq{SessionID: "s1", JobID: string(id)})
	if err != nil {
		t.Fatal(err)
	}
	if v.(map[string]any)["outcome"] != "requested" {
		t.Fatalf("kill value = %v", v)
	}
	select {
	case reason := <-p.reason:
		if reason != wire.Canceled+" by the user" {
			t.Fatalf("cancel reason = %q", reason)
		}
	case <-time.After(time.Second):
		t.Fatal("producer was not canceled")
	}
}

func TestOutputFrames_SoftByteBudget(t *testing.T) {
	chunks := []jobs.JobChunk{
		{At: 7, Text: "aaaa", Channel: "stdout"},
		{At: 11, Text: "bbbbbbbbbb", Channel: "stderr"},
		{At: 21, Text: "cc"},
	}
	frames := outputFrames(chunks, 23, true, 8)
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2 (%v)", len(frames), frames)
	}
	if frames[0]["next"] != int64(21) || frames[0]["lossy"] != true || len(frames[0]["chunks"].([]any)) != 2 {
		t.Fatalf("first frame = %v", frames[0])
	}
	if frames[1]["next"] != int64(23) || frames[1]["lossy"] != nil {
		t.Fatalf("second frame = %v", frames[1])
	}
	second := frames[0]["chunks"].([]any)[1].(map[string]any)
	if second["channel"] != "stderr" || second["at"] != int64(11) {
		t.Fatalf("chunk wire = %v", second)
	}
	if empty := outputFrames(nil, 5, true, 8); len(empty) != 1 || empty[0]["lossy"] != true {
		t.Fatalf("lossy-only read must still emit one frame: %v", empty)
	}
}
