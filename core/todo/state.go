package todo

// Per-session todo cache + log fold + commit, mirroring dsh tool-todo's
// whole-list snapshot semantics:
//
//   - Each `todo_write` call replaces the entire list (last-write-wins fold).
//   - The session log is the durable source of truth; the cache is a fold
//     projection reseeded on first access (resume path).
//   - A turn boundary resets the projection to nil (dsh stateSchema init:
//     turn/start returns null, turn/end keeps the finished checklist visible).
//
// The cache lives in a per-registry map keyed by session id; the per-session
// entry is created lazily and never evicted while the session lives. Session
// disposal (dsh session/disposed) lets us drop the entry — the live session
// store calls Forget from its on-disposed listener.

import (
	"encoding/json"
	"fmt"
	"sync"

	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

// Registry is the per-session todo cache (dsh tool-todo's per-session state).
type Registry struct {
	mu     sync.Mutex
	states map[string]*sessionState
}

func NewRegistry() *Registry {
	return &Registry{states: map[string]*sessionState{}}
}

// sessionState holds one session's current todo list. The list pointer is
// replaced on every commit; the fold reseeds from the session log on first
// access after resume.
type sessionState struct {
	items []TodoItem
	// seeded tracks whether items has been initialized from a fold. False
	// until first State call; a nil items slice with seeded=true means
	// "folded and found no todo/write events yet" (the canonical null).
	seeded bool
}

// State returns the session's current todo list (nil until the first
// todo_write). The fold runs once per session — subsequent calls reuse the
// cache. Callers must NOT mutate the returned slice; use Commit for writes.
func (r *Registry) State(sess *session.Session) []TodoItem {
	if sess == nil {
		return nil
	}
	r.mu.Lock()
	st, ok := r.states[sess.ID()]
	if !ok {
		st = &sessionState{}
		r.states[sess.ID()] = st
	}
	if !st.seeded {
		st.items = foldTodos(sess)
		st.seeded = true
	}
	items := st.items
	r.mu.Unlock()
	if len(items) == 0 {
		return nil
	}
	out := make([]TodoItem, len(items))
	copy(out, items)
	return out
}

// Commit replaces the session's list wholesale and appends the durable event.
// Returns the previous list (nil if none) for callers that want to report a
// delta. The caller must have already validated items per ToolValidate.
//
// The session.Append happens outside the registry lock — session.Append may
// itself block on the scheduler lock, and we never want to hold our mutex
// across a Session boundary.
func (r *Registry) Commit(sess *session.Session, items []TodoItem) []TodoItem {
	if sess == nil {
		return nil
	}
	r.mu.Lock()
	st, ok := r.states[sess.ID()]
	if !ok {
		st = &sessionState{seeded: true}
		r.states[sess.ID()] = st
	}
	prev := st.items
	st.items = append([]TodoItem(nil), items...)
	r.mu.Unlock()

	sess.Append(WriteEventType, WriteEvent{Todos: items})
	return prev
}

// Forget drops one session's cache (called on session disposal; the durable
// log is unaffected — resume re-seeds from the log).
func (r *Registry) Forget(sessionID string) {
	r.mu.Lock()
	delete(r.states, sessionID)
	r.mu.Unlock()
}

// foldTodos folds the session log for the latest todo/write payload. Returns
// nil when no todo/write event exists. Mirrors dsh `apply: (state, event) =>
// event.data.todos` for the last-write-wins rule.
//
// Defensive: a malformed todo/write (not an array, bad shape) returns the
// last-known-good list rather than nil — replay must not lose committed work
// because of one corrupted entry. The companion invariant catches the bad
// shape at write time; this is the resume path's fail-quiet fallback.
func foldTodos(sess *session.Session) []TodoItem {
	var out []TodoItem
	for _, ev := range sess.Events() {
		if ev.Type != WriteEventType {
			continue
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil {
			continue
		}
		var payload struct {
			Todos []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"todos"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			continue
		}
		out = out[:0]
		for _, it := range payload.Todos {
			if it.Content == "" || !IsValidStatus(it.Status) {
				// Skip malformed entries; do not abort the fold.
				continue
			}
			out = append(out, TodoItem{Content: it.Content, Status: Status(it.Status)})
		}
	}
	return out
}

// FoldForProjection is the projection adapter used by host/apiproxy: the
// `todos` projection value the Web composer reads. It applies dsh's turn/start
// reset (dsh apply: turn/start → null; turn/end keeps the finished checklist
// visible) on top of the last-write-wins fold.
//
// Returns nil for "no current list" — both "never written" and "cleared by a
// later turn/start" map to nil, matching the dsh wire shape (TodoItem[] | null).
//
// The seedLength parameter follows dsh's session-projections convention:
// a fork folds only events at or after seedLength, so a child never inherits
// the parent's active checklist.
func FoldForProjection(sess *session.Session, seedLength int) []TodoItem {
	events := sess.Events()
	if seedLength < 0 {
		seedLength = 0
	}
	if seedLength > len(events) {
		seedLength = len(events)
	}
	items := foldTodosFromSlice(events[seedLength:])
	return items
}

func foldTodosFromSlice(events []session.Event) []TodoItem {
	var lastWrite []TodoItem
	// turnOpen tracks whether the most recent turn boundary leaves a visible
	// list. dsh: turn/start returns null (clears), turn/end keeps the
	// finished list visible. We model the same: every turn/start after the
	// last write resets the projection; turn/end does nothing.
	clearedByTurnStart := false
	for _, ev := range events {
		switch ev.Type {
		case "turn/start":
			clearedByTurnStart = true
			lastWrite = nil
		case WriteEventType:
			clearedByTurnStart = false
			raw, err := losslessjson.Marshal(ev.Data)
			if err != nil {
				continue
			}
			var payload struct {
				Todos []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"todos"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				continue
			}
			lastWrite = lastWrite[:0]
			for _, it := range payload.Todos {
				if it.Content == "" || !IsValidStatus(it.Status) {
					continue
				}
				lastWrite = append(lastWrite, TodoItem{Content: it.Content, Status: Status(it.Status)})
			}
		}
	}
	_ = clearedByTurnStart // captured implicitly: lastWrite is nil after any turn/start
	if len(lastWrite) == 0 {
		return nil
	}
	out := make([]TodoItem, len(lastWrite))
	copy(out, lastWrite)
	return out
}

// ToolErrorf is the tool-side error helper. The tool body wraps validation
// failures in this so the caller can map them to a stable wire code without
// leaking the dsh message verbatim (the message itself stays verbatim to keep
// the model prompt stable).
type ToolError struct {
	Code    string
	Message string
}

func (e *ToolError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// Validate normalizes and validates a candidate list per the dsh body checks:
//   - every item.content is non-empty after trimming
//   - no duplicate content within one call (case-sensitive, on the trimmed
//     value, dsh verbatim)
//   - status is one of pending | in_progress | completed
//   - if allowParallelInProgress is false, at most one item may be in_progress
//
// Returns a canonical slice (content trimmed) on success; *ToolError on failure.
func Validate(raw []TodoItem, allowParallel bool) ([]TodoItem, *ToolError) {
	out := make([]TodoItem, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	active := 0
	for i, it := range raw {
		// dsh: trim, then check empty — content with leading/trailing
		// whitespace is accepted as long as the trimmed form is non-empty.
		trimmed := trim(it.Content)
		if trimmed == "" {
			return nil, &ToolError{
				Code:    "invalid_todo",
				Message: "invalid todo: `content` must be a non-empty string",
			}
		}
		if !IsValidStatus(string(it.Status)) {
			return nil, &ToolError{
				Code:    "invalid_todo",
				Message: fmt.Sprintf("invalid todo: status at index %d is not one of pending|in_progress|completed", i),
			}
		}
		if _, dup := seen[trimmed]; dup {
			return nil, &ToolError{
				Code:    "invalid_todo",
				Message: fmt.Sprintf("invalid todos: duplicate content %q", trimmed),
			}
		}
		seen[trimmed] = struct{}{}
		if it.Status == StatusInProgress {
			active++
		}
		out = append(out, TodoItem{Content: trimmed, Status: it.Status})
	}
	if !allowParallel && active > 1 {
		return nil, &ToolError{
			Code:    "invalid_todo",
			Message: fmt.Sprintf("invalid todos: at most one task may be in_progress (got %d)", active),
		}
	}
	return out, nil
}

// trim strips leading and trailing whitespace per dsh toTodoList. A blank
// string after trim, or a string that had interior whitespace stripped only
// at the edges (content.trim() === content), is rejected by Validate above.
func trim(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
