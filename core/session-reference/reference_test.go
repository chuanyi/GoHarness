package sessionreference

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/compaction"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// Reference values computed with Node (Buffer base64url of JSON.stringify).
func TestURIMatchesJS(t *testing.T) {
	for id, want := range map[string]string{
		"session-abc": "dsh-session:InNlc3Npb24tYWJjIg",
		"会话<x>&":      "dsh-session:IuS8muivnTx4PiYi",
	} {
		if got := EncodeURI(id); got != want {
			t.Fatalf("EncodeURI(%q) = %s, want %s", id, got, want)
		}
		back, err := DecodeURI(want)
		if err != nil || back != id {
			t.Fatalf("DecodeURI(%s) = %q, %v", want, back, err)
		}
	}
	if got := FormatMention(Input{SessionID: "s1", Label: `a]b\c`}); got != `@[a\]b\\c](dsh-session:InMxIg)` {
		t.Fatalf("FormatMention = %s", got)
	}
	if got := tagSafe(map[string]string{"t": "<tag>&"}); got != `{"t":"\u003ctag>&"}` {
		t.Fatalf("tagSafe = %s", got)
	}
}

func TestDecodeRejectsNonCanonical(t *testing.T) {
	for _, uri := range []string{"dsh-session:", "dsh-session:!!", "dsh-session:InMxIg==", "other:InMxIg", "dsh-session:MTIz"} {
		var e *Error
		if _, err := DecodeURI(uri); !errors.As(err, &e) || e.Code != CodeInvalidReference {
			t.Fatalf("DecodeURI(%q) err = %v", uri, err)
		}
	}
}

func TestParseText(t *testing.T) {
	text := "see " + FormatMention(Input{SessionID: "s1", Label: `a]b`}) + " and " + EncodeURI("s2") + "."
	got, refs, err := ParseText(text)
	if err != nil {
		t.Fatal(err)
	}
	if got != "see @a]b and @s2." {
		t.Fatalf("text = %q", got)
	}
	if len(refs) != 2 || refs[0] != (Input{"s1", "a]b"}) || refs[1] != (Input{"s2", "s2"}) {
		t.Fatalf("refs = %+v", refs)
	}
	if _, _, err := ParseText("@[x](dsh-session:bad!)"); err == nil {
		t.Fatal("malformed markdown mention accepted")
	}
}

func userMsg(text string) llm.Message {
	return llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock(text)}, llm.Source{Kind: llm.SourceUser})
}

func assistantMsg(text string) llm.Message {
	return llm.NewAssistantMessage([]llm.ContentBlock{llm.NewTextBlock(text)}, llm.Source{Kind: llm.SourceModel})
}

func TestRetainDropsOldestThenTruncates(t *testing.T) {
	surface := []llm.Message{
		llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock("SUMMARY")}, compaction.CheckpointSource("c1", "")),
		userMsg(strings.Repeat("a", 400)),
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.NewTextBlock("injected")}, Source: llm.Source{Kind: "plugin", Plugin: "x"}},
		assistantMsg(strings.Repeat("b", 400)),
		userMsg(strings.Repeat("c", 2000)),
	}
	snap := Snapshot{SessionID: "src", Cwd: "E:/w", Surface: surface}
	full, ok := Retain(snap, "SRC", 1<<20)
	if !ok || full.Stats.Truncated || full.Stats.OriginalMessages != 4 || !full.Stats.Compacted {
		t.Fatalf("full retain = %+v", full.Stats)
	}
	r, ok := Retain(snap, "SRC", 1200)
	if !ok {
		t.Fatal("retain failed")
	}
	if n := len(tagSafe(r.Data)); n > 1200 {
		t.Fatalf("rendered %d bytes > budget", n)
	}
	conv := r.Data.Conversation
	// Checkpoint kept, both middle messages dropped, newest truncated.
	if len(conv) != 2 || conv[0].Text != "SUMMARY" || !strings.Contains(conv[1].Text, "UTF-8 bytes …]") {
		t.Fatalf("conversation = %+v", conv)
	}
	if r.Stats.OmittedMessages != 2 || r.Stats.OmittedBytes <= 800 || !r.Stats.Truncated || len(r.FullData.Conversation) != 4 {
		t.Fatalf("stats = %+v", r.Stats)
	}
	if _, ok := Retain(snap, "SRC", 50); ok {
		t.Fatal("fixed data larger than the budget must fail")
	}
}

type owner struct {
	id   string
	sess *session.Session
}

func (o owner) ID() string                        { return o.id }
func (o owner) Session() *session.Session         { return o.sess }
func (o owner) Options() agent.CreateAgentOptions { return agent.CreateAgentOptions{} }

func fixture(t *testing.T, cfg Config) (*Service, *session.Store) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	src := store.Prepare("src", session.PrepareOptions{Cwd: "E:/w"})
	src.Append("session/title", map[string]any{"title": "SOURCE TITLE"})
	src.Append("user/message", userMsg("what is <b>?"))
	src.Append("assistant/message", map[string]any{"turn": 1, "step": 1, "message": assistantMsg("B is bold")})
	store.Prepare("target", session.PrepareOptions{Cwd: "E:/w"})
	store.Prepare("elsewhere", session.PrepareOptions{Cwd: "E:/other"})
	return New(ctx, store, nil, cfg), store
}

func TestPrepareMessages(t *testing.T) {
	svc, store := fixture(t, Config{})
	target, _ := store.Get("target")
	in := userMsg("compare " + FormatMention(Input{SessionID: "src", Label: "SOURCE TITLE"}) + " please")
	in.Source.RpcID = "rpc-1"
	out, err := svc.PrepareMessages(context.Background(), agentStub{o: owner{"target", target}}, []llm.Message{in})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("messages = %d", len(out))
	}
	if out[0].ID != in.ID || out[0].Source.RpcID != "rpc-1" || out[0].Content[0].Text != "compare @SOURCE TITLE please" {
		t.Fatalf("direct = %+v", out[0])
	}
	ctxText := out[1].Content[0].Text
	if out[1].Source.Kind != "session-reference" || out[1].Source.Form != "recall" || out[1].Source.Version != 1 {
		t.Fatalf("context source = %+v", out[1].Source)
	}
	if !strings.HasPrefix(ctxText, "## Referenced sessions") || !strings.Contains(ctxText, `"text":"what is \u003cb>?"`) ||
		!strings.Contains(ctxText, `"capturedThroughSeq":2`) || !strings.HasSuffix(ctxText, "</referenced-sessions>") {
		t.Fatalf("context text = %s", ctxText)
	}
	refs := out[1].Source.References.([]map[string]any)
	if refs[0]["label"] != "SOURCE TITLE" || refs[0]["truncated"] != false {
		t.Fatalf("references = %+v", refs)
	}
	// A message without mentions passes through untouched.
	plain := userMsg("hi")
	out, _ = svc.PrepareMessages(context.Background(), agentStub{o: owner{"target", target}}, []llm.Message{plain})
	if len(out) != 1 || out[0].ID != plain.ID {
		t.Fatal("plain message changed")
	}
}

func TestPrepareFailures(t *testing.T) {
	svc, store := fixture(t, Config{MaxReferences: 1})
	target, _ := store.Get("target")
	o := owner{"target", target}
	cases := map[string][]Input{
		CodeSelfReference: {{SessionID: "target"}},
		CodeTooMany:       {{SessionID: "src"}, {SessionID: "elsewhere"}},
		CodeReadFailed:    {{SessionID: "ghost"}},
	}
	for code, refs := range cases {
		_, err := svc.Prepare(context.Background(), o, refs)
		var e *Error
		if !errors.As(err, &e) || e.Code != code {
			t.Fatalf("%s: err = %v", code, err)
		}
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	var e *Error
	if _, err := svc.Prepare(cctx, o, []Input{{SessionID: "src"}}); !errors.As(err, &e) || e.Code != CodeCancelled {
		t.Fatalf("canceled err = %v", err)
	}
	// Duplicates collapse before the count limit.
	if _, err := svc.Prepare(context.Background(), o, []Input{{SessionID: "src"}, {SessionID: "src"}}); err != nil {
		t.Fatalf("duplicate refs: %v", err)
	}
}

func TestCandidates(t *testing.T) {
	svc, store := fixture(t, Config{})
	target, _ := store.Get("target")
	got := svc.Candidates(target.Header(), "", 10)
	if len(got) != 2 || got[0].SessionID != "src" || !got[0].SameWorkspace || got[1].SessionID != "elsewhere" || got[1].SameWorkspace {
		t.Fatalf("candidates = %+v", got)
	}
	if got[0].Label != "SOURCE TITLE" || got[0].Mention != FormatMention(Input{SessionID: "src", Label: "SOURCE TITLE"}) {
		t.Fatalf("src candidate = %+v", got[0])
	}
	if q := svc.Candidates(target.Header(), "source", 10); len(q) != 1 || q[0].SessionID != "src" {
		t.Fatalf("title query = %+v", q)
	}
	if q := svc.Candidates(target.Header(), "OTHER", 10); len(q) != 1 || q[0].SessionID != "elsewhere" {
		t.Fatalf("cwd query = %+v", q)
	}
	if q := svc.Candidates(target.Header(), "", 1); len(q) != 1 {
		t.Fatalf("limit = %d", len(q))
	}
}

// agentStub adapts owner to agent.Agent for PrepareMessages; other
// methods are unused (nil embedded interface).
type agentStub struct {
	agent.Agent
	o owner
}

func (a agentStub) ID() string                        { return a.o.ID() }
func (a agentStub) Session() *session.Session         { return a.o.Session() }
func (a agentStub) Options() agent.CreateAgentOptions { return a.o.Options() }
