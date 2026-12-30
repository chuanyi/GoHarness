// Package todo is the Go port of @deepseek-ai/dsh-tool-todo: a per-session
// structured task list exposed through a single whole-list todo_write tool,
// whose state lives in the durable session event log as `todo/write` snapshots
// (last-write-wins fold) and a `todos` projection key for the Web composer's
// todo strip.
//
// The package's three source files mirror dsh's `src/{index,types,invariant}.ts`:
//
//   - types.go     — pure types and status constants (the one home of the
//     `todos` projection-key shape; `SessionProjectionMap` is
//     augmented via a Go-side type, see types_projection.go).
//   - state.go     — per-session cache + fold + commit + turn/start reset.
//   - tools.go     — the single `todo_write` tool: whole-list replacement,
//     validation, output with counts.
//   - plugin.go    — loader registration + Plugin() factory.
//
// Wire shape parity with dsh (packages/todo/tool-todo/src/types.ts): the
// `todo/write` event payload is `{todos: TodoItem[]}`; each TodoItem is
// `{content: string, status: 'pending' | 'in_progress' | 'completed'}`; the
// `todos` projection value is `TodoItem[] | null` (null before the first
// write AND after the next turn begins — see dsh apply()).
package todo

// Status is one of the three lifecycle states a todo may occupy.
type Status string

const (
	StatusPending    Status = "pending"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
)

// AllStatuses is the runtime set the tool uses to narrow model input.
var AllStatuses = []Status{StatusPending, StatusInProgress, StatusCompleted}

// IsValidStatus reports whether s is a known lifecycle state.
func IsValidStatus(s string) bool {
	switch Status(s) {
	case StatusPending, StatusInProgress, StatusCompleted:
		return true
	default:
		return false
	}
}

// TodoItem is one entry of the whole-list snapshot. Deliberately minimal:
// a human-readable `content` line and a three-state `status`. No id, no
// priority, no activeForm — the list is replaced wholesale on every write
// (last-write-wins), so entries need no stable identity.
//
// Wire parity with dsh: keys are `content` and `status`; status is the literal
// string `pending` / `in_progress` / `completed`.
type TodoItem struct {
	Content string `json:"content"`
	Status  Status `json:"status"`
}

// TodoCount is the per-status totals the tool returns. Field names match dsh
// verbatim (`inProgress`, not `in_progress`) — the model's downstream code
// depends on this camelCase.
type TodoCount struct {
	Pending    int `json:"pending"`
	InProgress int `json:"inProgress"`
	Completed  int `json:"completed"`
}

// Counts folds a list of TodoItems into per-status totals.
func Counts(items []TodoItem) TodoCount {
	var c TodoCount
	for _, it := range items {
		switch it.Status {
		case StatusPending:
			c.Pending++
		case StatusInProgress:
			c.InProgress++
		case StatusCompleted:
			c.Completed++
		}
	}
	return c
}

// WriteEventType is the durable session event type carrying one whole-list
// snapshot. The session log is the source of truth; the in-memory cache is
// disposable.
const WriteEventType = "todo/write"

// WriteEvent is the durable event payload. It is also what the projection
// adapter emits to the Web composer on every `todo/write` append.
type WriteEvent struct {
	Todos []TodoItem `json:"todos"`
}
