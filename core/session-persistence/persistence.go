// Package persistence is the Go port of @deepseek-ai/dsh-session-persistence
// (JSONL backend subset): the ctx service "sessionPersistence" that durably
// stores session logs as zstd-compressed JSONL files — one per session,
// header line first, then events.
//
// Phase 2a scope and adaptations:
//   - The in-memory Session stays the source of truth; Checkpoint rewrites
//     the file atomically (temp + rename), so a crash never leaves a torn
//     log. Incremental append + streaming zstd arrives with the write-behind
//     coordinator when sessions grow large.
//   - Durability policy (dsh session-checkpoint-policy): the agent loop
//     calls Checkpoint before every model request and at turn end — the loop
//     owns that call because gocordis waterfalls/listeners must not block.
//   - The session/flush event enqueues a flush in a background goroutine
//     (listeners run under the scheduler lock and cannot do IO).
package persistence

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	sessiontitle "go-harness/core/session-title"
	"go-harness/util/atomicfile"
	"go-harness/util/losslessjson"
)

// homeProvider is the boot home service shape (an interface avoids a boot
// import cycle; boot.Home implements it).
type homeProvider interface {
	SessionsDirPath() string
}

// Store is the ctx service "sessionPersistence".
type Store struct {
	ctx *cordis.Context
	dir string

	mu       sync.Mutex
	dirty    map[string]bool
	sessions map[string]*session.Session // live view, refreshed from the store on demand
	writeMu  sync.Mutex                  // serializes file writes (checkpoint vs background flusher)
	// writes 计数在途 checkpoint 写；WaitIdle 等待其清零。调用方须保证
	// 调用后无新写开始（所有回合已结束、flusher 已退出）。
	writes sync.WaitGroup

	// 冷会话解析缓存（dsh SessionPreparations：容量 5 的 ready-entry
	// LRU）。吸收反复冷读（subagent listing 的候选全量读）；revision
	// （文件 size+mtime）校验跨进程重写；会话变 live（Restore）时调用
	// Release 摘除——live 期间的后续写入不得被旧解析遮蔽。Go 对象由
	// GC 管理生命周期，借阅 pin 无内存安全意义，故不移植 dsh 的 pin
	// 语义（被驱逐条目若仍在被使用，调用方引用保证其存活）。
	coldMu    sync.Mutex
	coldCap   int
	coldOrder []string // LRU：front=最近使用，back=最旧
	cold      map[string]*coldEntry
}

// coldEntry is one cached cold parse.
type coldEntry struct {
	sess     *session.Session
	revision fileRevision
}

// fileRevision is the dsh persistence.listSnapshots revision equivalent
// (file size + mtime): a changed file invalidates the cached parse.
type fileRevision struct {
	size    int64
	modTime int64 // UnixNano
}

// defaultColdCacheSize mirrors dsh DEFAULT_PREPARED_SESSION_CACHE_SIZE.
const defaultColdCacheSize = 5

// NewStore creates the persistence service bound to ctx, writing under dir.
func NewStore(ctx *cordis.Context, dir string) *Store {
	return &Store{
		ctx:      ctx,
		dir:      dir,
		dirty:    map[string]bool{},
		sessions: map[string]*session.Session{},
		coldCap:  defaultColdCacheSize,
		cold:     map[string]*coldEntry{},
	}
}

// FilePath returns the log file path for a session id.
func (st *Store) FilePath(id string) string {
	return filepath.Join(st.dir, id+".jsonl.zst")
}

// Summary is the durable per-session summary projection row (dsh
// session-stats projection + session-projection-cache subset): a fold
// shortcut, never an authority — it can be stale but never wrong. Written
// atomically on every checkpoint so session.list serves cold sessions with
// zero full-log reads.
type Summary struct {
	UpdatedAt int64 `json:"updatedAt"` // last event time (unix ms)
	TurnCount int64 `json:"turnCount"` // turn/start occurrences
	LastSeq   int64 `json:"lastSeq"`
	// Title is the folded session/title (last-wins). It is what lets
	// session.list name a cold session without decompressing its log —
	// without it every session in a workspace renders as the workspace
	// directory basename. Absent in sidecars written before it existed;
	// callers treat "" as "no title" and the next checkpoint repairs it.
	Title string `json:"title,omitempty"`
}

// SummaryPath returns the summary sidecar path for a session id.
func (st *Store) SummaryPath(id string) string {
	return filepath.Join(st.dir, id+".summary.json")
}

// ReadSummary reads the summary projection row. A missing row (sessions
// persisted before the projection existed) is not an error; callers treat
// os.IsNotExist as "no summary, use header fields".
func (st *Store) ReadSummary(id string) (Summary, error) {
	raw, err := os.ReadFile(st.SummaryPath(id))
	if err != nil {
		return Summary{}, err
	}
	var s Summary
	if err := json.Unmarshal(raw, &s); err != nil {
		return Summary{}, fmt.Errorf("persistence: bad summary: %w", err)
	}
	return s, nil
}

// track keeps a live reference for a session (from session/created or the
// session/event firehose).
func (st *Store) track(s *session.Session) {
	st.mu.Lock()
	st.sessions[s.ID()] = s
	st.mu.Unlock()
}

// Track adopts a session into the persistence view — the resume path: a
// session restored from disk never fires session/created, but its
// checkpoints must still write.
func (st *Store) Track(s *session.Session) {
	st.track(s)
	st.markDirty(s.ID())
}

// markDirty records that a session has unpersisted events.
func (st *Store) markDirty(id string) {
	st.mu.Lock()
	st.dirty[id] = true
	st.mu.Unlock()
}

// Create persists the header of a newly prepared session.
func (st *Store) Create(s *session.Session) error {
	st.track(s)
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	return st.write(s)
}

// Checkpoint writes the session's full log to disk (atomic rewrite).
// Blocking IO — callers run it in their own goroutine (the agent loop), not
// under the scheduler lock.
//
// Returning nil means every event marked before the call is on disk: the
// dirty check runs under writeMu, so a "clean" answer also waits out an
// in-flight write of the same events. The flag clears before the write
// snapshots the log, so an append landing mid-write stays dirty for the
// next checkpoint instead of being dropped with the flag.
func (st *Store) Checkpoint(id string) error {
	st.writes.Add(1)
	defer st.writes.Done()
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	st.mu.Lock()
	_, dirty := st.dirty[id]
	s := st.sessions[id]
	if dirty && s != nil {
		delete(st.dirty, id)
	}
	st.mu.Unlock()
	if !dirty || s == nil {
		return nil
	}
	if err := st.write(s); err != nil {
		st.markDirty(id)
		return err
	}
	return nil
}

// WaitIdle waits for every in-flight checkpoint write to finish (test
// teardown: called after all turns ended, so no new write can start).
func (st *Store) WaitIdle() { st.writes.Wait() }

// Flush synchronously writes a single session to disk and waits for
// completion (dsh ctx.sessions.flush(session) wrapper). The schedule
// runtime uses this as its durable barrier between tool-driven
// appends and the runtime's dispatch appends — a partial write would
// break at-least-once semantics on resume.
//
// ctx is honored: cancellation makes the call return promptly without
// blocking on disk IO. Callers that need a fire-and-forget barrier
// should still pair this with the existing background-flush listener
// (cordis.OnParallel on session.FlushEvent, see trackSessions below).
func (st *Store) Flush(ctx context.Context, sess *session.Session) error {
	if sess == nil {
		return fmt.Errorf("persistence: flush: nil session")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Checkpoint is the barrier: it writes when dirty and otherwise waits
	// out an in-flight write of this session's events. It must not wait
	// on the store-wide WaitIdle — that races other sessions' Add from
	// zero (a WaitGroup reuse panic) and starves under steady writes.
	done := make(chan error, 1)
	go func() { done <- st.Checkpoint(sess.ID()) }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("persistence: flush %q: %w", sess.ID(), err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// IDs lists the persisted session ids (files named <id>.jsonl.zst).
// Missing directories yield an empty list — a fresh home is not an error.
func (st *Store) IDs() ([]string, error) {
	des, err := os.ReadDir(st.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	ids := make([]string, 0, len(des))
	for _, de := range des {
		id, ok := strings.CutSuffix(de.Name(), ".jsonl.zst")
		if de.IsDir() || !ok {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// Snapshot is one persisted session's lightweight observation (dsh
// SessionPersistenceSnapshot subset): the id plus an opaque revision token.
// Equal revisions of the same id mean an unchanged log; unequal revisions
// promise nothing.
type Snapshot struct {
	ID       string
	Revision string
}

// Snapshots lists the persisted sessions with their revisions (file size +
// mtime, dsh persistence.list) from a single directory read — no log is
// opened, so corpus-wide observers (the search index reconcile) can skip
// unchanged sessions without decompressing them.
func (st *Store) Snapshots() ([]Snapshot, error) {
	des, err := os.ReadDir(st.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]Snapshot, 0, len(des))
	for _, de := range des {
		id, ok := strings.CutSuffix(de.Name(), ".jsonl.zst")
		if de.IsDir() || !ok {
			continue
		}
		fi, err := de.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue // removed between ReadDir and Info
			}
			return nil, err
		}
		rev := fileRevision{size: fi.Size(), modTime: fi.ModTime().UnixNano()}
		out = append(out, Snapshot{ID: id, Revision: rev.String()})
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// String renders the revision as the opaque token Snapshots exposes.
func (r fileRevision) String() string {
	return strconv.FormatInt(r.size, 10) + ":" + strconv.FormatInt(r.modTime, 10)
}

// Load reads a session log back from disk (the resume path).
func (st *Store) Load(id string) (*session.Session, error) {
	f, err := os.Open(st.FilePath(id))
	if err != nil {
		return nil, fmt.Errorf("persistence: %w", err)
	}
	defer func() { _ = f.Close() }()
	return readLog(f)
}

// statRev snapshots the stored file's revision.
func (st *Store) statRev(id string) (fileRevision, error) {
	fi, err := os.Stat(st.FilePath(id))
	if err != nil {
		return fileRevision{}, err
	}
	return fileRevision{size: fi.Size(), modTime: fi.ModTime().UnixNano()}, nil
}

// touchLocked moves id to the LRU front (caller holds coldMu).
func (st *Store) touchLocked(id string) {
	for i, v := range st.coldOrder {
		if v == id {
			copy(st.coldOrder[i:], st.coldOrder[i+1:])
			st.coldOrder[len(st.coldOrder)-1] = ""
			st.coldOrder = st.coldOrder[:len(st.coldOrder)-1]
			break
		}
	}
	st.coldOrder = append([]string{id}, st.coldOrder...)
}

// dropLocked removes id from the cache (caller holds coldMu).
func (st *Store) dropLocked(id string) {
	delete(st.cold, id)
	for i, v := range st.coldOrder {
		if v == id {
			copy(st.coldOrder[i:], st.coldOrder[i+1:])
			st.coldOrder[len(st.coldOrder)-1] = ""
			st.coldOrder = st.coldOrder[:len(st.coldOrder)-1]
			break
		}
	}
}

// evictLocked drops the oldest entries beyond capacity (caller holds
// coldMu).
func (st *Store) evictLocked() {
	for len(st.coldOrder) > st.coldCap {
		oldest := st.coldOrder[len(st.coldOrder)-1]
		st.dropLocked(oldest)
	}
}

// ColdSize returns the number of cold-session parses currently cached in
// the LRU (capacity = coldCap). Diagnostic surface — used by
// host.runtimeStats so an operator can tell whether cold reads are
// keeping the parsed log around beyond the live window.
func (st *Store) ColdSize() int {
	st.coldMu.Lock()
	defer st.coldMu.Unlock()
	return len(st.cold)
}

// Bytes estimates the Go-heap footprint of cold-session parses held in
// the LRU. Counts only cold entries; live sessions are surfaced via
// session.Store.Bytes() (the live store is the authoritative owner).
func (st *Store) Bytes() int64 {
	st.coldMu.Lock()
	defer st.coldMu.Unlock()
	var sum int64
	for _, e := range st.cold {
		if e != nil && e.sess != nil {
			sum += e.sess.Bytes()
		}
	}
	return sum
}

// LoadCached returns a parsed cold session, sharing a cached parse while
// the stored file is unchanged (dsh SessionPreparations + revision
// validation). If the file changes between stat and load (a concurrent
// writer), the fresh parse is returned uncached.
func (st *Store) LoadCached(id string) (*session.Session, error) {
	revBefore, err := st.statRev(id)
	if err != nil {
		return nil, fmt.Errorf("persistence: %w", err)
	}
	st.coldMu.Lock()
	if e, ok := st.cold[id]; ok && e.revision == revBefore {
		st.touchLocked(id)
		st.coldMu.Unlock()
		return e.sess, nil
	}
	st.coldMu.Unlock()

	sess, err := st.Load(id)
	if err != nil {
		return nil, err
	}
	revAfter, rerr := st.statRev(id)
	if rerr != nil || revAfter != revBefore {
		return sess, nil // 竞态窗口内被重写：不缓存这次解析
	}
	st.coldMu.Lock()
	st.cold[id] = &coldEntry{sess: sess, revision: revBefore}
	st.touchLocked(id)
	st.evictLocked()
	st.coldMu.Unlock()
	return sess, nil
}

// Release removes a cached cold parse — call once the session entered the
// live store (Restore): checkpoints will rewrite the file, and the stale
// parse must not shadow the live session on a later cold read.
func (st *Store) Release(id string) {
	st.coldMu.Lock()
	st.dropLocked(id)
	st.coldMu.Unlock()
}

// ReadHeader reads only the persisted header line of one session (the
// subagent listing corpus: lineage/origin classification without loading a
// whole log — the dsh persistence.list header read).
func (st *Store) ReadHeader(id string) (session.Header, error) {
	f, err := os.Open(st.FilePath(id))
	if err != nil {
		return session.Header{}, fmt.Errorf("persistence: %w", err)
	}
	defer func() { _ = f.Close() }()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return session.Header{}, fmt.Errorf("persistence: %w", err)
	}
	defer zr.Close()
	reader := bufio.NewReader(zr)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return session.Header{}, fmt.Errorf("persistence: %w", err)
	}
	var header session.Header
	if err := json.Unmarshal(bytes.TrimSpace(line), &header); err != nil {
		return session.Header{}, fmt.Errorf("persistence: bad header: %w", err)
	}
	return header, nil
}

// Stat returns the persisted session header for a cold session, or
// (nil, nil) when the session is unknown (dsh sessionPersistence.stat
// compatibility for workspaceFileScope resolution). The header
// pointer is non-nil only when a record exists.
func (st *Store) Stat(id string) (*session.Header, error) {
	h, err := st.ReadHeader(id)
	if err != nil {
		// ReadHeader wraps the open error; os.IsNotExist does not unwrap.
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &h, nil
}

// write atomically rewrites the session file: header line, then events, all
// zstd-compressed. Writers serialize: the agent-loop checkpoint and the
// background flusher can both hold a session, and Windows refuses renaming
// over a concurrently replaced target. The summary projection sidecar rides
// the same checkpoint: log first, summary second — a crash in between
// leaves the summary older (stale, never wrong). The caller holds writeMu.
func (st *Store) write(s *session.Session) error {
	if err := os.MkdirAll(st.dir, 0o755); err != nil {
		return err
	}
	header, err := json.Marshal(s.Header())
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(zw, "%s\n", header); err != nil {
		return err
	}
	// 摘要投影随同一遍历折出（session-stats 的 whole-value 折叠）。
	events := s.Events()
	var (
		turnCount int64
		lastSeq   int64
		title     string
		updatedAt = s.Header().CreatedAt
	)
	for _, ev := range events {
		if ev.Type == "turn/start" {
			turnCount++
		}
		// 标题同为 last-wins 折叠；复用 core/session-title 的实现，
		// 进程内只此一份 fold（两份实现是"可陈旧不可错"变成错的方式）。
		if t := sessiontitle.TitleOf(ev); t != "" {
			title = t
		}
		if ev.Time > updatedAt {
			updatedAt = ev.Time
		}
		lastSeq = ev.Seq
	}
	// 事件行走存储边界打包（dsh packChunkRuns：≥3 连续同类 delta run
	// 一行；打包行是存储编码，读取时展开，永不进入 Session.events）。
	for _, ln := range packChunkRuns(events) {
		var line []byte
		var rowErr error
		if ln.run != nil {
			line, rowErr = marshalChunkRow(events, ln.run)
		} else {
			line, rowErr = json.Marshal(events[ln.event])
		}
		if rowErr != nil {
			return rowErr
		}
		if _, err = fmt.Fprintf(zw, "%s\n", line); err != nil {
			return err
		}
	}
	if err = zw.Close(); err != nil {
		return err
	}
	if err = atomicWriteFile(st.FilePath(s.ID()), buf.Bytes()); err != nil {
		return err
	}
	sum, err := json.Marshal(Summary{UpdatedAt: updatedAt, TurnCount: turnCount, LastSeq: lastSeq, Title: title})
	if err != nil {
		return err
	}
	return atomicWriteFile(st.SummaryPath(s.ID()), sum)
}

// atomicWriteFile writes data via temp file + rename.
func atomicWriteFile(path string, data []byte) error {
	// Windows-safe: a rename refused by an open reader is retried.
	return atomicfile.WriteFile(path, data)
}

// readLog parses a persisted log: first line is the header, following lines
// are events. Event data decodes through the lossless policy (json.Number
// preserved) — the session log invariant must survive persistence.
func readLog(r io.Reader) (*session.Session, error) {
	zr, err := zstd.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("persistence: %w", err)
	}
	defer zr.Close()

	// Read lines with an unbounded reader, not bufio.Scanner: packed
	// tool-call-chunks rows (chunkrows.go) intentionally batch many
	// streaming events into a single JSONL line, so a line can legitimately
	// exceed any fixed token-size cap (observed: 1.8MB for one row). A
	// bufio.Scanner with a fixed max buffer fails such a line with
	// "token too long" and aborts the whole session load.
	br := bufio.NewReaderSize(zr, 1<<16)

	first := true
	var header session.Header
	var events []session.Event
	var readErr error
	for {
		var line []byte
		line, readErr = br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if readErr != nil {
				break
			}
			continue
		}
		if first {
			if err := json.Unmarshal(trimmed, &header); err != nil {
				return nil, fmt.Errorf("persistence: bad header: %w", err)
			}
			first = false
		} else {
			var raw struct {
				Seq       int64             `json:"seq"`
				Time      int64             `json:"time"`
				Type      string            `json:"type"`
				Data      json.RawMessage   `json:"data"`
				SurfaceOp session.SurfaceOp `json:"surfaceOp"`
				Sources   []int64           `json:"sourceEventSeqs,omitempty"`
			}
			if err := json.Unmarshal(trimmed, &raw); err != nil {
				return nil, fmt.Errorf("persistence: bad event: %w", err)
			}
			// 打包行展开回原始事件（dsh decodeStorageRecord；双模式识别——
			// 旧文件无打包行，逐行即逐事件）。
			if isChunkRowType(raw.Type) {
				expanded, err := decodeChunkRow(raw.Seq, raw.Time, raw.Type, raw.Data)
				if err != nil {
					return nil, fmt.Errorf("persistence: bad chunk row: %w", err)
				}
				events = append(events, expanded...)
			} else {
				data, err := losslessjson.Unmarshal(raw.Data)
				if err != nil {
					return nil, fmt.Errorf("persistence: bad event data: %w", err)
				}
				events = append(events, session.Event{Seq: raw.Seq, Time: raw.Time, Type: raw.Type, Data: data, SurfaceOp: raw.SurfaceOp, SourceEventSeqs: raw.Sources})
			}
		}
		if readErr != nil {
			break
		}
	}
	if readErr != nil && readErr != io.EOF {
		return nil, fmt.Errorf("persistence: %w", readErr)
	}
	if first {
		return nil, fmt.Errorf("persistence: empty log file")
	}
	return session.FromLog(header, events), nil
}

func init() { loader.Register("session-persistence", Plugin()) }

// Plugin provides the sessionPersistence service, tracks sessions, and
// flushes on session/flush + session disposal (dsh: session-persistence +
// session-checkpoint-policy; the per-request checkpoint is driven by the
// agent loop).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "session-persistence",
		Inject: []string{"sessions", "home"},
		Apply: func(ctx *cordis.Context, config any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("session-persistence: home service missing")
			}
			dir := configDir(config, home.SessionsDirPath())

			st := NewStore(ctx, dir)

			// Flush requests (from the session/flush event and the firehose)
			// queue to a background flusher — listeners run under the
			// scheduler lock and must not do IO.
			flushCh := make(chan []string, 16)
			dispose := st.trackSessions(flushCh)

			// flushDone 在 flusher goroutine 退出时关闭：处置器等待它，
			// 保证 fiber 处置完成后不再有落盘写入（测试 TempDir 清理与
			// serve 关停都不会撞上仍打开的文件）。
			flushDone := make(chan struct{})
			if err := ctx.Go(func(gctx context.Context) error {
				defer close(flushDone)
				for {
					select {
					case <-gctx.Done():
						return nil
					case ids := <-flushCh:
						for _, id := range ids {
							_ = st.Checkpoint(id)
						}
					}
				}
			}); err != nil {
				_ = dispose()
				return err
			}

			_, err := ctx.Provide("sessionPersistence", st, nil)
			if err != nil {
				_ = dispose()
				return err
			}
			// 异步处置：等待 flusher 退出的 join 阶段在 cancelStd（fiber
			// 最先注册、最后处置）之后、调度器锁之外运行——同步处置器
			// 会先于 stdCtx 取消执行，等 flushDone 必然死锁。
			return ctx.EffectAsync(func() (func() error, error) {
				return func() error {
					_ = dispose()
					<-flushDone
					// Graceful shutdown: persist what is still dirty.
					if err := st.FlushAll(); err != nil {
						ctx.Logger().Warn("session-persistence: final flush failed", "error", err)
					}
					return nil
				}, nil
			})
		},
	}
}

func configDir(config any, def string) string {
	if m, ok := config.(map[string]any); ok {
		if d, ok := m["dir"].(string); ok && d != "" {
			return d
		}
	}
	return def
}

// appendFlushDebounce bounds how long an appended event may stay only in
// memory when no turn-end flush follows it.
const appendFlushDebounce = 500 * time.Millisecond

// trackSessions wires the firehose/flush listeners and returns a disposer.
// Listeners only do in-memory bookkeeping: the actual IO happens in the
// background flusher (or in the agent loop's explicit Checkpoint calls).
func (st *Store) trackSessions(flushCh chan []string) func() error {
	disposers := make([]func(), 0, 3)

	// A new session becomes dirty immediately (its header needs persisting);
	// the first checkpoint writes header + events.
	disposeOn, err := cordis.On(st.ctx, session.SessionCreated, func(p session.CreatedPayload) {
		st.track(p.Session)
		st.markDirty(p.Session.ID())
		st.enqueue(flushCh, []string{p.Session.ID()})
	})
	if err == nil {
		disposers = append(disposers, disposeOn)
	}
	// Every append also arms a short debounced checkpoint: an append
	// outside a turn (a rename, a pin, a settings-driven event) has no
	// turn-end session/flush behind it and would otherwise stay in memory
	// until the next turn — a restart lost it, and cold list rows kept
	// serving the pre-append checkpoint (dsh's jsonl writer persists each
	// append promptly).
	var timerMu sync.Mutex
	var timer *time.Timer
	disposeEv, err := cordis.On(st.ctx, session.SessionEvent, func(p session.EventPayload) {
		st.markDirty(p.SessionID)
		timerMu.Lock()
		if timer == nil {
			timer = time.AfterFunc(appendFlushDebounce, func() {
				timerMu.Lock()
				timer = nil
				timerMu.Unlock()
				st.mu.Lock()
				ids := make([]string, 0, len(st.dirty))
				for id := range st.dirty {
					ids = append(ids, id)
				}
				st.mu.Unlock()
				st.enqueue(flushCh, ids)
			})
		}
		timerMu.Unlock()
	})
	disposers = append(disposers, func() {
		timerMu.Lock()
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		timerMu.Unlock()
	})
	if err == nil {
		disposers = append(disposers, disposeEv)
	}
	disposeFlush, err := cordis.OnParallel(st.ctx, session.FlushEvent, func(struct{}) error {
		st.mu.Lock()
		ids := make([]string, 0, len(st.dirty))
		for id := range st.dirty {
			ids = append(ids, id)
		}
		st.mu.Unlock()
		st.enqueue(flushCh, ids)
		return nil
	})
	if err == nil {
		disposers = append(disposers, disposeFlush)
	}
	return func() error {
		for _, d := range disposers {
			d()
		}
		return nil
	}
}

// enqueue hands flush ids to the background flusher without blocking.
func (st *Store) enqueue(flushCh chan []string, ids []string) {
	if len(ids) == 0 {
		return
	}
	select {
	case flushCh <- ids:
	default: // flusher busy; the next checkpoint or flush event catches up
	}
}

// FlushAll writes every dirty session (used by tests and shutdown paths).
func (st *Store) FlushAll() error {
	st.mu.Lock()
	ids := make([]string, 0, len(st.dirty))
	for id := range st.dirty {
		ids = append(ids, id)
	}
	st.mu.Unlock()
	var errs []string
	for _, id := range ids {
		if err := st.Checkpoint(id); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("persistence: %s", strings.Join(errs, "; "))
	}
	return nil
}
