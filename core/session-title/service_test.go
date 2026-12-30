package sessiontitle

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// ---- adapters ----

// titleAdapter answers every auxiliary call with one fixed line and records
// what it was asked.
type titleAdapter struct {
	text   string
	system chan string
}

func (a *titleAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	select {
	case a.system <- opts.System:
	default:
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: a.text}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

// failingAdapter always errors, exercising "the fallback must survive".
type failingAdapter struct{}

func (failingAdapter) Stream(_ context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return yield(llm.StreamChunk{
		Type:    llm.ChunkFinish,
		Reason:  llm.FinishError,
		Failure: &llm.LlmFailure{Code: "auth", Message: "no api key"},
	})
}

// ---- harness ----

type titleHarness struct {
	ctx   *cordis.Context
	store *session.Store
	svc   *Service
}

func bootTitle(t *testing.T, adapter llm.Adapter, config map[string]any) *titleHarness {
	t.Helper()
	ctx := cordis.New()
	t.Cleanup(func() { _ = ctx.Dispose() })
	for _, p := range []*cordis.Plugin{session.Plugin(), llm.Plugin()} {
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		t.Fatal("llm service missing")
	}
	if adapter != nil {
		if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ctx.Plugin(Plugin(), config); err != nil {
		t.Fatalf("mount session-title: %v", err)
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	svc, ok := cordis.GetAs[*Service](ctx, "sessionTitle")
	if !ok {
		t.Fatal("sessionTitle service missing")
	}
	return &titleHarness{ctx: ctx, store: store, svc: svc}
}

// requestHeader appends the routing event the model revision waits for.
func requestHeader(sess *session.Session, provider, model string) {
	sess.Append("request/header", map[string]any{
		"header": map[string]any{
			"config": map[string]any{"provider": provider, "model": model},
			"system": "",
			"tools":  []any{},
		},
	})
}

// awaitTitle polls the log until a title with one of the wanted source kinds
// lands. The worker is a goroutine, so every assertion here is a poll.
func awaitTitle(t *testing.T, sess *session.Session, kinds ...string) Snapshot {
	t.Helper()
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := FoldTitle(sess.Events()); ok && want[snap.Source.Kind] {
			return snap
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap, ok := FoldTitle(sess.Events())
	t.Fatalf("no %v title within the deadline (got %+v, present=%v)", kinds, snap, ok)
	return Snapshot{}
}

// assertNoTitleChange gives the worker time to misbehave and asserts it did
// not.
func assertNoTitleChange(t *testing.T, sess *session.Session, want string) {
	t.Helper()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		snap, ok := FoldTitle(sess.Events())
		if !ok {
			if want != "" {
				t.Fatalf("title disappeared, want %q", want)
			}
		} else if snap.Title != want {
			t.Fatalf("title = %q, want it to stay %q", snap.Title, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- tests ----

// The headline behavior: a human message makes the session name itself, first
// deterministically and then with the model — without which every session in
// a workspace renders under the workspace directory name.
func TestFallbackThenProviderRevision(t *testing.T) {
	adapter := &titleAdapter{text: "修复标题显示缺陷", system: make(chan string, 1)}
	h := bootTitle(t, adapter, nil)
	sess := h.store.Prepare("s1", session.PrepareOptions{})

	sess.Append("user/message", llm.NewUserMessage("帮我修复会话列表里标题显示成工作区名字的缺陷"))

	// 兜底先落地：此时还没有 request/header，模型修订必须等路由。
	fallback := awaitTitle(t, sess, SourceFallback)
	if fallback.Title == "" || fallback.Pinned() {
		t.Fatalf("fallback snapshot = %+v", fallback)
	}
	if len(fallback.MessageSeqs) != 1 {
		t.Fatalf("fallback must cite the message it came from: %+v", fallback)
	}

	// 路由事件放行模型修订。
	requestHeader(sess, "test", "m")
	provider := awaitTitle(t, sess, SourceProvider)
	if provider.Title != "修复标题显示缺陷" {
		t.Fatalf("provider title = %q", provider.Title)
	}
	if provider.Source.Model == nil || provider.Source.Model.Provider != "test" || provider.Source.Model.Model != "m" {
		t.Fatalf("provider route provenance = %+v", provider.Source)
	}
	select {
	case system := <-adapter.system:
		if !strings.Contains(system, "concise title") {
			t.Fatalf("system prompt = %q", system)
		}
	default:
		t.Fatal("adapter never saw a system prompt")
	}
}

// A failing auxiliary call (no API key, refusal, timeout) must degrade to
// "the title stays deterministic", never to "the session has no name".
func TestProviderFailureKeepsFallback(t *testing.T) {
	h := bootTitle(t, failingAdapter{}, nil)
	sess := h.store.Prepare("s2", session.PrepareOptions{})
	sess.Append("user/message", llm.NewUserMessage("hello there my friend"))
	fallback := awaitTitle(t, sess, SourceFallback)
	requestHeader(sess, "test", "m")
	assertNoTitleChange(t, sess, fallback.Title)
}

// A user rename pins: automatic generation must never overwrite it, and the
// pin has to survive a resume — session.FromLog replays without emitting, so
// the in-memory flag is gone and only re-folding the log can tell.
func TestUserRenamePins(t *testing.T) {
	adapter := &titleAdapter{text: "模型标题", system: make(chan string, 1)}
	h := bootTitle(t, adapter, nil)
	sess := h.store.Prepare("s3", session.PrepareOptions{})
	sess.Append(EventType, EventData("我自己起的名字", nil, Source{Kind: SourceUser}))

	sess.Append("user/message", llm.NewUserMessage("随便问点什么"))
	requestHeader(sess, "test", "m")
	assertNoTitleChange(t, sess, "我自己起的名字")

	// Resume：日志原样回放到一个新进程状态里，内存 pinned 标志不存在。
	h2 := bootTitle(t, adapter, nil)
	resumed := session.FromLog(sess.Header(), sess.Events())
	h2.store.Restore(resumed)
	resumed.Append("user/message", llm.NewUserMessage("恢复之后再问一句"))
	requestHeader(resumed, "test", "m")
	assertNoTitleChange(t, resumed, "我自己起的名字")
}

// Only genuine human messages drive the title. The compaction checkpoint is
// the dangerous impostor: it is a real user-role message in the log.
func TestSyntheticUserMessagesDoNotTitle(t *testing.T) {
	h := bootTitle(t, failingAdapter{}, nil)
	sess := h.store.Prepare("s4", session.PrepareOptions{})

	checkpoint := llm.NewUserMessage("## Primary Request and Intent")
	checkpoint.Source = llm.Source{Kind: llm.SourcePlugin, Plugin: "compact"}
	sess.Append("user/message", checkpoint)

	toolResult := llm.NewUserMessage("tool output text")
	toolResult.Source = llm.Source{Kind: llm.SourceTool, CallID: "c1"}
	sess.Append("user/message", toolResult)

	assertNoTitleChange(t, sess, "")
	if _, ok := FoldTitle(sess.Events()); ok {
		t.Fatal("synthetic user/message events must not produce a title")
	}
}

// first-prompt cadence: subagent children get the deterministic fallback (so
// their breadcrumb crumb is not the workspace directory name) but never spend
// an extra model call — their display name is the parent's catalog label.
func TestSubagentChildSkipsProviderRevision(t *testing.T) {
	adapter := &titleAdapter{text: "不该出现的模型标题", system: make(chan string, 1)}
	h := bootTitle(t, adapter, nil)
	sess := h.store.Prepare("child_1", session.PrepareOptions{
		ParentSession: "parent_1",
		Origin:        "subagent",
	})
	sess.Append("user/message", llm.NewUserMessage("delegated task for the child"))
	fallback := awaitTitle(t, sess, SourceFallback)
	requestHeader(sess, "test", "m")
	assertNoTitleChange(t, sess, fallback.Title)
}

// all-prompts cadence re-revises on later messages; first-prompt does not.
func TestAllPromptsCadenceRevisesAgain(t *testing.T) {
	adapter := &titleAdapter{text: "第一次", system: make(chan string, 1)}
	h := bootTitle(t, adapter, map[string]any{
		"llm": map[string]any{"mode": ModeAllPrompts},
	})
	sess := h.store.Prepare("s5", session.PrepareOptions{})
	requestHeader(sess, "test", "m")
	sess.Append("user/message", llm.NewUserMessage("第一个问题"))
	if got := awaitTitle(t, sess, SourceProvider); got.Title != "第一次" {
		t.Fatalf("first revision = %q", got.Title)
	}
	adapter.text = "第二次"
	sess.Append("user/message", llm.NewUserMessage("第二个问题"))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := FoldTitle(sess.Events()); ok && snap.Title == "第二次" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("all-prompts cadence did not re-revise")
}

func TestResolveConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := resolveConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FallbackMaxWords != 5 || cfg.FallbackMaxBytes != 40 || cfg.MaxTitleBytes != 80 {
		t.Fatalf("defaults = %+v", cfg)
	}
	if !cfg.LLM.Auto || cfg.LLM.Mode != ModeFirstPrompt || cfg.LLM.MaxOutputTokens != 64 {
		t.Fatalf("llm defaults = %+v", cfg.LLM)
	}
	if _, err := resolveConfig(map[string]any{"fallbackMaxBytes": 200}); err == nil {
		t.Fatal("fallbackMaxBytes above maxTitleBytes must be rejected")
	}
	if _, err := resolveConfig(map[string]any{"llm": map[string]any{"mode": "sometimes"}}); err == nil {
		t.Fatal("unknown cadence must be rejected")
	}
	if _, err := resolveConfig(map[string]any{"llm": map[string]any{"provider": "p"}}); err == nil {
		t.Fatal("a half provider/model pair must be rejected")
	}
}

// The title must never reach the model's conversation surface.
func TestTitleEventStaysOffSurface(t *testing.T) {
	h := bootTitle(t, nil, map[string]any{"llm": map[string]any{"auto": false}})
	sess := h.store.Prepare("s6", session.PrepareOptions{})
	sess.Append("user/message", llm.NewUserMessage("a question worth titling"))
	awaitTitle(t, sess, SourceFallback)
	for _, msg := range sess.Surface() {
		raw, _ := json.Marshal(msg)
		if strings.Contains(string(raw), "messageSeqs") {
			t.Fatalf("session/title leaked into the surface: %s", raw)
		}
	}
}
