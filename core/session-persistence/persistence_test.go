package persistence

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	sessiontitle "go-harness/core/session-title"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

func TestCheckpointLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)

	store := session.NewStore(ctx)
	sess := store.Prepare("sess_1", session.PrepareOptions{Cwd: `E:\work`})
	st.track(sess)
	st.markDirty("sess_1")

	// Events including a big int64 (lossless round-trip through the file).
	sess.Append("user/message", llm.NewUserMessage("你好"))
	sess.Append("tool/result", map[string]any{"n": 9007199254740993})

	if err := st.Checkpoint("sess_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sess_1.jsonl.zst")); err != nil {
		t.Fatalf("file missing: %v", err)
	}

	loaded, err := st.Load("sess_1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Header().ID != "sess_1" || loaded.Header().Cwd != `E:\work` || loaded.Header().Version != 0 {
		t.Fatalf("header: %+v", loaded.Header())
	}
	if !reflect.DeepEqual(loaded.Events(), sess.Events()) {
		t.Fatalf("events differ after round-trip:\n loaded %+v\n orig   %+v", loaded.Events(), sess.Events())
	}
	// The big int must survive exactly.
	raw, err := losslessjson.Marshal(loaded.Events()[1].Data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("big int corrupted in persisted log: %s", raw)
	}
}

// TestLoadOversizedLine locks in that a single persisted JSONL line can
// exceed any fixed token-size cap. Observed in production: a packed
// tool-call-chunks row (chunkrows.go) grew to 1.8MB for one streaming tool
// call, and the old bufio.Scanner(cap 1<<20) failed every load of that
// session with "bufio.Scanner: token too long" — which in turn poisoned
// every session-query-sqlite reconcile (it aborts on the first cold-load
// error), breaking content search for the whole workspace.
func TestLoadOversizedLine(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)

	store := session.NewStore(ctx)
	sess := store.Prepare("sess_big", session.PrepareOptions{})
	st.track(sess)
	st.markDirty("sess_big")

	big := strings.Repeat("x", 2<<20) // 2MB, past the old 1MB scanner cap
	sess.Append("tool/result", map[string]any{"output": big})

	if err := st.Checkpoint("sess_big"); err != nil {
		t.Fatal(err)
	}

	loaded, err := st.Load("sess_big")
	if err != nil {
		t.Fatalf("load with oversized line: %v", err)
	}
	if !reflect.DeepEqual(loaded.Events(), sess.Events()) {
		t.Fatalf("events differ after round-trip with oversized line")
	}
}

func TestCheckpointSkipsCleanSession(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	if err := st.Checkpoint("no_such_session"); err != nil {
		t.Fatalf("clean checkpoint must be a no-op: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "no_such_session.jsonl.zst")); !os.IsNotExist(err) {
		t.Fatal("clean session must not be written")
	}
}

// TestCheckpointWritesSummaryProjection 验证摘要投影 sidecar（dsh
// session-stats + projection-cache 子集）：checkpoint 顺带折出
// updatedAt/turnCount/lastSeq；缺失行（投影前持久化的会话）读作不存在。
func TestCheckpointWritesSummaryProjection(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)

	store := session.NewStore(ctx)
	sess := store.Prepare("sum_1", session.PrepareOptions{})
	st.track(sess)
	st.markDirty("sum_1")

	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append("user/message", map[string]any{"id": "m1"})
	sess.Append("turn/start", map[string]any{"turn": 2})
	sess.Append("assistant/message", map[string]any{"id": "m2"})

	if err := st.Checkpoint("sum_1"); err != nil {
		t.Fatal(err)
	}

	sum, err := st.ReadSummary("sum_1")
	if err != nil {
		t.Fatalf("summary read: %v", err)
	}
	if sum.TurnCount != 2 {
		t.Fatalf("turnCount = %d, want 2", sum.TurnCount)
	}
	if sum.LastSeq != 3 {
		t.Fatalf("lastSeq = %d, want 3", sum.LastSeq)
	}
	events := sess.Events()
	if sum.UpdatedAt != events[3].Time {
		t.Fatalf("updatedAt = %d, want last event time %d", sum.UpdatedAt, events[3].Time)
	}

	// 投影前持久化的会话：无 summary 行不是错误。
	if _, err := st.ReadSummary("missing"); err == nil {
		t.Fatal("missing summary must read as absent")
	}
}

// 标题随同一遍 checkpoint 折出（last-wins）。session.list 的冷路径只读
// 这张侧车行——没有它，重启后同一工作区下的每个会话都显示成工作区
// 目录名。
func TestSummaryFoldsTitle(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)

	store := session.NewStore(ctx)
	sess := store.Prepare("title_1", session.PrepareOptions{})
	st.track(sess)
	st.markDirty("title_1")

	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append(sessiontitle.EventType,
		sessiontitle.EventData("兜底标题", []int64{0}, sessiontitle.Source{Kind: sessiontitle.SourceFallback}))
	sess.Append(sessiontitle.EventType,
		sessiontitle.EventData("模型改写后的标题", []int64{0}, sessiontitle.Source{Kind: sessiontitle.SourceProvider}))

	if err := st.Checkpoint("title_1"); err != nil {
		t.Fatal(err)
	}
	sum, err := st.ReadSummary("title_1")
	if err != nil {
		t.Fatalf("summary read: %v", err)
	}
	if sum.Title != "模型改写后的标题" {
		t.Fatalf("summary title = %q, want the last one", sum.Title)
	}

	// 无标题事件的会话：Title 留空（旧侧车同理），前端回退到原行为。
	plain := store.Prepare("title_2", session.PrepareOptions{})
	st.track(plain)
	st.markDirty("title_2")
	plain.Append("turn/start", map[string]any{"turn": 1})
	if err = st.Checkpoint("title_2"); err != nil {
		t.Fatal(err)
	}
	sum, err = st.ReadSummary("title_2")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Title != "" {
		t.Fatalf("untitled session summary title = %q, want empty", sum.Title)
	}
}

// persistOne 建一个带 n 个事件的持久化会话（冷缓存测试共用）。
func persistOne(t *testing.T, st *Store, store *session.Store, id string, n int) {
	t.Helper()
	sess := store.Prepare(id, session.PrepareOptions{})
	st.track(sess)
	st.markDirty(id)
	for i := 0; i < n; i++ {
		sess.Append("user/message", map[string]any{"id": fmt.Sprintf("m%d", i)})
	}
	if err := st.Checkpoint(id); err != nil {
		t.Fatal(err)
	}
}

// TestColdCacheLruEviction 容量 5 的 LRU：超容驱逐最旧；touch 刷新
// 位置（dsh SessionPreparations）。
func TestColdCacheLruEviction(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	store := session.NewStore(ctx)

	for i := 1; i <= 6; i++ {
		persistOne(t, st, store, fmt.Sprintf("s%d", i), i)
	}
	for i := 1; i <= 6; i++ {
		if _, err := st.LoadCached(fmt.Sprintf("s%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.cold) != 5 {
		t.Fatalf("cold size = %d, want 5", len(st.cold))
	}
	if _, ok := st.cold["s1"]; ok {
		t.Fatal("s1 must be evicted (oldest)")
	}

	// touch s2（命中刷新），再插入 s7 → 驱逐最旧的 s3。
	if _, err := st.LoadCached("s2"); err != nil {
		t.Fatal(err)
	}
	persistOne(t, st, store, "s7", 7)
	if _, err := st.LoadCached("s7"); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.cold["s3"]; ok {
		t.Fatalf("s3 must be evicted after touch(s2) + insert(s7): order=%v", st.coldOrder)
	}
	if _, ok := st.cold["s2"]; !ok {
		t.Fatal("touched s2 must survive")
	}
}

// TestColdCacheRevisionInvalidation 文件被重写后（revision 变化），
// LoadCached 必须丢弃旧解析（dsh fileRevision 校验）。
func TestColdCacheRevisionInvalidation(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	store := session.NewStore(ctx)
	persistOne(t, st, store, "rev_1", 2)

	first, err := st.LoadCached("rev_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events()) != 2 {
		t.Fatalf("first load = %d events", len(first.Events()))
	}

	// 另一个进程视角：同名会话重写为 3 个事件。
	ctx2 := cordis.New()
	st2 := NewStore(ctx2, dir)
	store2 := session.NewStore(ctx2)
	persistOne(t, st2, store2, "rev_1", 3)

	second, err := st.LoadCached("rev_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Events()) != 3 {
		t.Fatalf("stale cached parse served after rewrite: %d events", len(second.Events()))
	}
	if second == first {
		t.Fatal("must be a fresh parse, not the stale object")
	}
}

// TestColdCacheRelease 会话变 live（Restore）时 Release 摘除缓存条目。
func TestColdCacheRelease(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	store := session.NewStore(ctx)
	persistOne(t, st, store, "rel_1", 1)

	cached, err := st.LoadCached("rel_1")
	if err != nil {
		t.Fatal(err)
	}
	st.Release("rel_1")
	if len(st.cold) != 0 {
		t.Fatalf("cold size = %d after release, want 0", len(st.cold))
	}
	// 再次冷读必须重新解析（不得复用被释放的条目对象）。
	again, err := st.LoadCached("rel_1")
	if err != nil {
		t.Fatal(err)
	}
	if again == cached {
		t.Fatal("reload after release must be a fresh parse")
	}
}

func TestLoadMissingSessionFails(t *testing.T) {
	st := NewStore(cordis.New(), t.TempDir())
	if _, err := st.Load("missing"); err == nil {
		t.Fatal("Load of a missing session must fail")
	}
}

// TestFlushPluginEndToEnd mounts session + persistence and verifies the
// session/flush event drives the background flusher.
func TestFlushPluginEndToEnd(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()

	// Provide home (the persistence plugin injects it).
	if _, err := ctx.Provide("home", testHome{dir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(session.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	fiber, err := ctx.Plugin(Plugin(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = fiber.Wait(); err != nil {
		t.Fatalf("persistence apply: %v", err)
	}
	// Join the background flusher before TempDir removes its files.
	t.Cleanup(func() {
		if err := fiber.Dispose(); err != nil {
			t.Errorf("dispose persistence: %v", err)
		}
	})

	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	sess := store.Prepare("sess_1", session.PrepareOptions{})
	sess.Append("user/message", llm.NewUserMessage("hi"))

	// session/flush event → background flusher writes the file.
	if err = cordis.Parallel(ctx, session.FlushEvent, struct{}{}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "sess_1.jsonl.zst")); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("flush event did not persist the session within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	loaded, err := NewStore(ctx, dir).Load("sess_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Events()) != 1 {
		t.Fatalf("loaded %d events, want 1", len(loaded.Events()))
	}
}

// testHome implements the homeProvider interface.
type testHome struct{ dir string }

func (h testHome) SessionsDirPath() string { return h.dir }

// TestReadHeader: the header line reads back without loading the full log.
func TestReadHeader(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	sess := session.NewStore(ctx).Prepare("h1", session.PrepareOptions{
		Cwd:             "E:/w",
		ParentSession:   "p1",
		Origin:          "subagent",
		DelegationDepth: 1,
	})
	if err := st.Create(sess); err != nil {
		t.Fatal(err)
	}
	h, err := st.ReadHeader("h1")
	if err != nil {
		t.Fatal(err)
	}
	if h.ParentSession != "p1" || h.Origin != "subagent" || h.DelegationDepth != 1 {
		t.Fatalf("ReadHeader lost lineage fields: %+v", h)
	}
	if _, err := st.ReadHeader("nope"); err == nil {
		t.Fatal("ReadHeader on a missing session must fail")
	}
}

// TestOutOfTurnAppendPersistsWithoutFlushEvent: an append with no turn-end
// session/flush behind it (a rename) still reaches disk after the append
// debounce. Before, it stayed dirty in memory until the next turn: a
// restart lost the rename and cold list rows kept the first-prompt title.
func TestOutOfTurnAppendPersistsWithoutFlushEvent(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	if _, err := ctx.Provide("home", testHome{dir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(session.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	fiber, err := ctx.Plugin(Plugin(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = fiber.Wait(); err != nil {
		t.Fatal(err)
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	sess := store.Prepare("sess_rn", session.PrepareOptions{})
	sess.Append("user/message", llm.NewUserMessage("first prompt"))
	// A turn-end flush lands the first event; everything before it is
	// settled on disk.
	if err = cordis.Parallel(ctx, session.FlushEvent, struct{}{}); err != nil {
		t.Fatal(err)
	}
	waitEvents := func(want int) bool {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if loaded, err := NewStore(ctx, dir).Load("sess_rn"); err == nil && len(loaded.Events()) == want {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	if !waitEvents(1) {
		t.Fatal("flush event did not persist the first event")
	}
	time.Sleep(2 * appendFlushDebounce) // let every pending debounce drain
	sess.Append(sessiontitle.EventType, sessiontitle.EventData("RENAMED", nil, sessiontitle.Source{Kind: sessiontitle.SourceUser}))
	if !waitEvents(2) {
		t.Fatal("out-of-turn append was not persisted within 5s")
	}
}

// Stat answers (nil, nil) for an unknown session: ReadHeader wraps the open
// error, which os.IsNotExist does not unwrap.
func TestStatUnknownSessionIsNil(t *testing.T) {
	st := NewStore(cordis.New(), t.TempDir())
	h, err := st.Stat("ghost")
	if err != nil || h != nil {
		t.Fatalf("Stat(ghost) = %v, %v; want nil, nil", h, err)
	}
}
