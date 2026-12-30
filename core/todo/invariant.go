package todo

// Package-owned strict todo-snapshot invariants. Mirrors dsh's
// packages/todo/tool-todo/src/invariant.ts:
//
//   - shape: every todo/write entry must be an object with non-empty
//     already-trimmed content and a status in {pending, in_progress, completed}
//   - dedupe: no content may repeat within one todo/write payload
//   - turn trace: a todo/write must land inside an open turn (between
//     turn/start and turn/end). A todo/write outside any turn is rejected.
//
// The companion runs as a session/event listener plus a session/created
// listener that seeds a per-session trace. Failures log a warning — go-harness
// has no runtime-diagnostics/invariants seam yet, so the
// companion degrades to a soft check rather than blocking the append. The
// invariant still runs every time, so a corrupted log surfaces loudly the
// next time the session is touched.
//
// Deliberately silent on the per-deployment parallel-active rule: that is a
// runtime policy, not a durable-shape rule (dsh invariant.ts comment).

import (
	"go-harness/core/session"
)

// TODOStatusSet is the closed set of valid statuses; mirrors the dsh constant.
var todoStatusSet = map[string]struct{}{
	"pending":     {},
	"in_progress": {},
	"completed":   {},
}

// turnTrace tracks whether the most recent turn boundary left a turn open.
// Open between turn/start and turn/end; closed initially and after turn/end.
type turnTrace struct {
	open bool
}

// advanceTrace walks one event into the trace.
func advanceTrace(tr *turnTrace, ev session.Event) {
	switch ev.Type {
	case "turn/start":
		tr.open = true
	case "turn/end":
		tr.open = false
	}
}

// validateShape checks one todo/write payload. Mirrors dsh validateTodos.
//
// Returns a non-empty message on the first violation found. The shape checks
// mirror dsh exactly so a corrupted session log surfaces the same diagnostic.
func validateShape(value any) string {
	arr, ok := value.([]any)
	if !ok {
		return "todo/write todos must be an array"
	}
	seen := map[string]struct{}{}
	for _, e := range arr {
		obj, ok := e.(map[string]any)
		if !ok {
			return "todo/write entries must be objects"
		}
		content, ok := obj["content"].(string)
		if !ok || content == "" || trim(content) != content {
			return "todo/write content must be non-empty and already trimmed"
		}
		status, ok := obj["status"].(string)
		if !ok {
			return "todo/write status must be a string"
		}
		if _, known := todoStatusSet[status]; !known {
			return "todo/write carries unknown status " + status
		}
		if _, dup := seen[content]; dup {
			return "todo/write repeats content " + content
		}
		seen[content] = struct{}{}
	}
	return ""
}

// seedTrace walks the whole log once and returns the tail trace. Used on
// session/created so a fresh-loaded session validates against the same trace
// shape a running session maintains.
func seedTrace(sess *session.Session) *turnTrace {
	tr := &turnTrace{open: false}
	for _, ev := range sess.Events() {
		advanceTrace(tr, ev)
	}
	return tr
}

// sessionTraces is the per-session trace map. The companion listener updates
// it incrementally after every event; session/created seeds it from the
// whole log. Disposal drops the entry (the live session store fires
// session/disposed and ForgetSession handles cache cleanup, but the trace
// lives in its own map so the listener can dispose it directly).
var sessionTraces = map[string]*turnTrace{}

// traceFor returns (and lazily seeds) the session's trace.
func traceFor(sess *session.Session) *turnTrace {
	if tr, ok := sessionTraces[sess.ID()]; ok {
		return tr
	}
	tr := seedTrace(sess)
	sessionTraces[sess.ID()] = tr
	return tr
}

// ForgetTrace drops one session's trace. Called from session/disposed via
// the plugin's listener.
func ForgetTrace(sessionID string) {
	delete(sessionTraces, sessionID)
}
