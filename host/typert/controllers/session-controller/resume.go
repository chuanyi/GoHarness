package sessioncontroller

// 启动会话索引 + 按需恢复（dsh 的 WorkspaceRegistry header 索引 +
// session-controller resolve() 的 Go 移植）：启动只读每个持久化会话的
// header（首行，不解压全日志——dsh sessionPersistence.list() "listing
// scales with session count, not log size"），按 header cwd 回挂工作区；
// 事件日志在 session.history/prompt/rename 等读口按需 materialize。
// 并发去重走 single-flight（dsh session-controller 的 resumes Map）。

import (
	"fmt"
	"sync"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

// loadCall is one in-flight materialization shared by concurrent callers.
type loadCall struct {
	done chan struct{}
	sess *session.Session
	err  error
}

// resumeIndex is session-controller's persisted-session index: a header
// cache (dsh WorkspaceRegistry headers Map) plus the single-flight
// materializer.
type resumeIndex struct {
	pst   *persistence.Store
	store *session.Store

	mu       sync.Mutex
	headers  map[string]session.Header
	inflight map[string]*loadCall
}

func newResumeIndex(pst *persistence.Store, store *session.Store) *resumeIndex {
	return &resumeIndex{
		pst:      pst,
		store:    store,
		headers:  map[string]session.Header{},
		inflight: map[string]*loadCall{},
	}
}

// indexPersistedSessions builds the header index and re-attaches each
// persisted session to the workspace matching its header cwd.
func (sc *Controller) indexPersistedSessions(pst *persistence.Store) {
	if pst == nil {
		return
	}
	idx := newResumeIndex(pst, sc.sessions)
	ids, err := pst.IDs()
	if err != nil {
		sc.ctx.Logger().Warn("session index: listing persisted sessions failed", "error", err)
		return
	}
	// Ensure the workspace registry is loaded so attach calls have a
	// workspace to attach to. The WorkspaceBackend interface guarantees
	// this is idempotent.
	if sc.workspaces != nil {
		sc.workspaces.LoadWorkspaces()
	}
	indexed := 0
	for _, id := range ids {
		header, err := pst.ReadHeader(id)
		if err != nil {
			sc.ctx.Logger().Warn("session index: header read failed", "session", id, "error", err)
			continue
		}
		idx.headers[id] = header
		indexed++
		// 按 header cwd 找回所属工作区；归档会话不回挂到工作区列表。
		// 子代理会话同样不回挂：它们继承父会话的 cwd，回挂会把每个子
		// 会话都写进 workspace.sessionIds 并落盘。
		cwd := header.Cwd
		if cwd == "" || header.Origin == subagentOrigin || (sc.workspaces != nil && sc.workspaces.IsArchived(id)) {
			continue
		}
		if sc.workspaces != nil {
			// An explicit association may differ from the absolute cwd.
			// Infer only missing membership, never add a second owner.
			if _, bound := sc.workspaces.WorkspaceOfSession(id); bound {
				continue
			}
			if wsID, _, ok := sc.workspaces.WorkspaceOfPath(cwd); ok {
				sc.workspaces.AttachSession(wsID, id)
			}
		}
	}
	sc.index = idx
	sc.ctx.Logger().Info("session header index complete", "indexed", indexed)
}

// Materialize is the exported materialize seam for sibling plugins
// (message-feedback) that must address a persisted session.
func (sc *Controller) Materialize(id string) (*session.Session, error) { return sc.materialize(id) }

// materialize resolves a live session for a read/write handler (dsh
// session-controller resolve()): live store wins; a persisted cold session
// loads on demand through the index.
func (sc *Controller) materialize(id string) (*session.Session, error) {
	if s, ok := sc.sessions.Get(id); ok {
		return s, nil
	}
	if sc.index == nil {
		return nil, fmt.Errorf("session-controller: session %q not found", id)
	}
	return sc.index.materialize(id)
}

// header resolves one persisted session header.
func (idx *resumeIndex) header(id string) (session.Header, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if h, ok := idx.headers[id]; ok {
		return h, true
	}
	if idx.pst == nil {
		return session.Header{}, false
	}
	h, err := idx.pst.ReadHeader(id)
	if err != nil {
		return session.Header{}, false
	}
	idx.headers[id] = h
	return h, true
}

// materialize resolves a live session for a read/write handler: the live
// store wins; otherwise the persisted log is loaded and restored on demand.
// Single-flight: concurrent callers share one load (dsh resumes Map).
func (idx *resumeIndex) materialize(id string) (*session.Session, error) {
	if s, ok := idx.store.Get(id); ok {
		return s, nil
	}
	if idx.pst == nil {
		return nil, fmt.Errorf("session-controller: session %q not live and persistence unavailable", id)
	}
	idx.mu.Lock()
	if lc, ok := idx.inflight[id]; ok {
		idx.mu.Unlock()
		<-lc.done
		return lc.sess, lc.err
	}
	lc := &loadCall{done: make(chan struct{})}
	idx.inflight[id] = lc
	idx.mu.Unlock()

	lc.sess, lc.err = idx.pst.LoadCached(id)
	if lc.err == nil {
		idx.store.Restore(lc.sess)
		idx.pst.Track(lc.sess)
		idx.pst.Release(id)
		idx.mu.Lock()
		idx.headers[id] = lc.sess.Header()
		idx.mu.Unlock()
	}
	close(lc.done)
	idx.mu.Lock()
	delete(idx.inflight, id)
	idx.mu.Unlock()
	return lc.sess, lc.err
}

// helper used during scan: turn a session-id into the workspace id (kept
// here for symmetry with the apiproxy version's indexPersistedSessions).
//
// In practice we use WorkspaceOfPath which already returns the workspace
// id, so the helper stays a no-op reservation for any future usage.
var _ = func() {}
