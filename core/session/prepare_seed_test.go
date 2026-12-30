package session

import (
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// TestPrepareWithSeedAndMeta: seed events are staged from seq 0 with the
// surface fold applied, the header records lineage fields, and no
// session/event fires for the staged events (detached staging).
func TestPrepareWithSeedAndMeta(t *testing.T) {
	ctx := cordis.New()
	st := NewStore(ctx)

	seedEv := Event{
		Seq:  99, // 来源日志里的序号；staging 必须重编号为 0
		Time: 123,
		Type: "user/message",
		Data: losslessjson.MustUnmarshal([]byte(`{"id":"m1","role":"user","content":[{"type":"text","text":"seed 内容"}],"source":{"kind":"user"}}`)),
		// 真实 fork 前缀来自父日志，surface 事件自带标记。
		SurfaceOp: SurfaceOp{Append: true},
	}
	fired := 0
	dispose, err := cordis.On(ctx, SessionEvent, func(EventPayload) { fired++ })
	if err != nil {
		t.Fatal(err)
	}
	defer dispose()

	s := st.Prepare("child_1", PrepareOptions{
		Cwd:             "E:\\work",
		ParentSession:   "parent_1",
		Origin:          "subagent",
		DelegationDepth: 2,
		Seed:            []Event{seedEv},
	})
	h := s.Header()
	if h.ParentSession != "parent_1" || h.Origin != "subagent" || h.DelegationDepth != 2 {
		t.Fatalf("header lineage not recorded: %+v", h)
	}
	if h.SeedLength != 1 {
		t.Fatalf("seedLength = %d, want 1", h.SeedLength)
	}
	events := s.Events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0].Seq != 0 {
		t.Fatalf("seed seq = %d, want 0 (renumbered)", events[0].Seq)
	}
	if fired != 0 {
		t.Fatalf("seed staging fired %d session/event, want 0 (detached)", fired)
	}
	// The seed message is surface-visible (the fork child sees the parent's
	// completed turns).
	if got := len(s.Surface()); got != 1 {
		t.Fatalf("surface = %d messages, want 1", got)
	}
}

// TestPrepareSeedRejected: a seed that violates the surface plan fails
// loudly before anything is written (a replace range that cannot exist).
func TestPrepareSeedRejected(t *testing.T) {
	ctx := cordis.New()
	st := NewStore(ctx)
	bad := []Event{{
		Type:      "compaction/summary",
		Data:      losslessjson.MustUnmarshal([]byte(`{"turn":1}`)),
		SurfaceOp: SurfaceOp{Replace: true, Start: 5, End: 2},
	}}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("invalid seed must be rejected")
		}
	}()
	st.Prepare("child_bad", PrepareOptions{Seed: bad})
}

// TestHeaderWireOmission: lineage zero-values stay off the wire (old
// clients and existing sessions never see new keys).
func TestHeaderWireOmission(t *testing.T) {
	ctx := cordis.New()
	st := NewStore(ctx)
	s := st.Prepare("plain_1", PrepareOptions{Cwd: "E:\\x"})
	raw, err := losslessjson.Marshal(s.Header())
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, key := range []string{"parentSession", "origin", "delegationDepth", "seedLength"} {
		if containsKey(text, key) {
			t.Fatalf("zero-value header must omit %q: %s", key, text)
		}
	}
	// The message role constant is re-exported here purely to keep the llm
	// import used in fixtures above.
	_ = llm.RoleUser
}

func containsKey(text, key string) bool {
	return len(text) >= len(key)+2 && (contains(text, "\""+key+"\"") || contains(text, key+":"))
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
