package sessiontitle

// The title service: the listener that notices an eligible human message and
// the worker that actually writes titles.
//
// The split is not stylistic. cordis.Emit holds the tree-wide scheduler lock
// for the whole listener chain (gocordis/cordis/events.go), so anything slow
// on a session/event listener freezes every plugin in the process — mount,
// Provide, dispose, all of it. The lock is reentrant, so Session.Append from
// a listener is safe; a multi-second llm.Stream is not. Therefore:
//
//	listener  — O(1) decode + enqueue. No sess.Events(), no IO, no LLM.
//	worker    — one ctx.Go goroutine: folds the log, appends the fallback,
//	            runs the model revision.

import (
	"context"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// jobQueueSize bounds the worker backlog. Jobs coalesce per session, so this
// is a session-count bound, not a message-rate bound.
const jobQueueSize = 64

// job is one request to (re)derive a session's title.
type job struct {
	sessionID  string
	throughSeq int64
	revision   int
}

// sessionState is the per-session bookkeeping the listener and worker share.
type sessionState struct {
	// revision increments on every event that invalidates in-flight work.
	// The worker drops a job whose revision is stale.
	revision int
	// pinned is a FAST PATH only: it goes true when this process observes a
	// user rename. It is deliberately NOT authoritative — session.FromLog
	// replays a resumed log without emitting, so after a restart this flag
	// is false even for a session the user renamed months ago. The worker
	// re-folds the log to decide for real.
	pinned bool
	// awaitingRoute holds a job that has a fallback title already but is
	// waiting for the conversation's request/header to resolve a model
	// route (dsh: the aux call must use the same route as the main turn).
	awaitingRoute *job
	// cancel aborts the in-flight model revision.
	cancel context.CancelFunc
	queued bool
}

// Service is the session-title service (ctx service "sessionTitle").
type Service struct {
	ctx   *cordis.Context
	store *session.Store
	llmrt *llm.LlmRuntime
	cfg   Config

	mu     sync.Mutex
	states map[string]*sessionState
	jobs   chan job
}

// Config returns the resolved configuration (test/introspection surface).
func (s *Service) Config() Config { return s.cfg }

// Get folds the session's current title.
func (s *Service) Get(sess *session.Session) (Snapshot, bool) {
	return FoldTitle(sess.Events())
}

// Rename pins a user-authored title. The caller normalizes and rejects empty
// input; this is the append + pin half, shared with the session.rename wire
// handler so both paths agree on the payload shape.
func (s *Service) Rename(sess *session.Session, title string) (session.Event, bool) {
	title = NormalizeTitle(title, s.cfg.MaxTitleBytes)
	if title == "" {
		return session.Event{}, false
	}
	return sess.Append(EventType, EventData(title, nil, Source{Kind: SourceUser})), true
}

// state returns the session's bookkeeping, creating it on demand. Caller
// holds s.mu.
func (s *Service) state(id string) *sessionState {
	st, ok := s.states[id]
	if !ok {
		st = &sessionState{}
		s.states[id] = st
	}
	return st
}

// onEvent is the session/event listener. It runs under the tree-wide
// scheduler lock: keep it O(1), allocation-light, and free of IO.
func (s *Service) onEvent(p session.EventPayload) {
	switch p.Event.Type {
	case EventType:
		s.onTitleEvent(p)
	case "user/message":
		s.onUserMessage(p)
	case "request/header":
		s.onRequestHeader(p)
	}
}

// onTitleEvent pins on a user rename and supersedes any automatic work.
func (s *Service) onTitleEvent(p session.EventPayload) {
	var data eventData
	if !decode(p.Event, &data) || data.Source.Kind != SourceUser {
		return
	}
	s.mu.Lock()
	st := s.state(p.SessionID)
	st.pinned = true
	st.revision++
	st.awaitingRoute = nil
	cancel := st.cancel
	st.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel() // 用户改名后仍在跑的模型修订必须作废，否则会覆盖用户标题
	}
}

// onUserMessage schedules title derivation for one eligible human message.
//
// The Source.Kind check is the whole filter: `user/message` also carries
// compaction checkpoints (kind=plugin/compact), tool results, subagent
// reports and coordinator relays, none of which describe what the session is
// about. See CollectMessages for the full list.
func (s *Service) onUserMessage(p session.EventPayload) {
	var msg llm.Message
	if !decode(p.Event, &msg) || msg.Source.Kind != llm.SourceUser {
		return
	}
	if CleanTitleText(MessageText(msg)) == "" {
		return
	}
	s.mu.Lock()
	st := s.state(p.SessionID)
	if st.pinned {
		s.mu.Unlock()
		return
	}
	st.revision++
	st.awaitingRoute = nil
	next := job{sessionID: p.SessionID, throughSeq: p.Event.Seq, revision: st.revision}
	st.queued = true
	cancel := st.cancel
	st.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.enqueue(next)
}

// onRequestHeader releases a job that was waiting for the conversation's
// model route. A brand-new session has no request/header when its first
// message lands, so the fallback runs immediately and the model revision
// waits here for the route the user's own turn resolved.
func (s *Service) onRequestHeader(p session.EventPayload) {
	s.mu.Lock()
	st, ok := s.states[p.SessionID]
	if !ok || st.awaitingRoute == nil || st.pinned {
		s.mu.Unlock()
		return
	}
	pending := *st.awaitingRoute
	st.awaitingRoute = nil
	st.queued = true
	s.mu.Unlock()
	s.enqueue(pending)
}

// enqueue hands one job to the worker, coalescing per session: a full queue
// drops the OLDEST job for the same session rather than the new one, and a
// wholly full queue drops the job with a warning (a lost title is a cosmetic
// regression, never a correctness one — the next message re-schedules).
func (s *Service) enqueue(j job) {
	select {
	case s.jobs <- j:
	default:
		s.ctx.Logger().Warn("session-title: job queue full, dropping", "session", j.sessionID)
		s.mu.Lock()
		if st, ok := s.states[j.sessionID]; ok {
			st.queued = false
		}
		s.mu.Unlock()
	}
}

// run drains the job queue until the fiber unloads.
func (s *Service) run(gctx context.Context) error {
	for {
		select {
		case <-gctx.Done():
			return nil
		case j := <-s.jobs:
			s.handle(gctx, j)
		}
	}
}

// handle derives one session's title: fallback first (so the sidebar stops
// showing the workspace directory name immediately), then the optional model
// revision.
func (s *Service) handle(gctx context.Context, j job) {
	s.mu.Lock()
	st := s.state(j.sessionID)
	st.queued = false
	stale := st.revision != j.revision
	s.mu.Unlock()
	if stale {
		return
	}

	// 只服务在线会话：从标题 worker materialize 冷会话会破坏懒恢复
	// （启动只建 header 索引，不解压任何日志）。
	sess, ok := s.store.Get(j.sessionID)
	if !ok {
		return
	}
	events := sess.Events()

	// 权威钉住判定。内存里的 pinned 只是快路径：resume 回放不发事件，
	// 重启后它恒为 false，只有重新折叠日志才知道用户是否改过名。
	snap, titled := FoldTitle(events)
	if titled && snap.Pinned() {
		s.mu.Lock()
		s.state(j.sessionID).pinned = true
		s.mu.Unlock()
		return
	}

	msgs := CollectMessages(events, j.throughSeq)
	if len(msgs) == 0 {
		return
	}

	if !titled {
		title := FallbackTitle(msgs[0].Text, s.cfg.FallbackMaxWords, s.cfg.FallbackMaxBytes)
		s.appendTitle(sess, j, title, []int64{msgs[0].Seq}, Source{Kind: SourceFallback})
	}

	s.reviseWithLlm(gctx, sess, j, msgs)
}

// appendTitle commits one automatic title, re-checking both supersession and
// the durable pin immediately before the append: the user may have renamed
// the session while this job was running (or while the model was streaming).
func (s *Service) appendTitle(sess *session.Session, j job, title string, seqs []int64, source Source) bool {
	if title == "" {
		return false
	}
	if snap, ok := FoldTitle(sess.Events()); ok && snap.Pinned() {
		return false
	}
	s.mu.Lock()
	st := s.state(j.sessionID)
	if st.pinned || st.revision != j.revision {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	sess.Append(EventType, EventData(title, seqs, source))
	return true
}

// awaitRoute parks a job until the session's next request/header.
func (s *Service) awaitRoute(j job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(j.sessionID)
	if st.pinned || st.revision != j.revision {
		return
	}
	parked := j
	st.awaitingRoute = &parked
}

// timeout is the model revision's wall-clock budget.
func (s *Service) timeout() time.Duration {
	return time.Duration(s.cfg.LLM.TimeoutMs) * time.Millisecond
}
