package todo

// The single todo_write tool — dsh parity (packages/todo/tool-todo/src/index.ts):
//
//   - whole-list replacement (the model sends the COMPLETE list every call;
//     there are no per-item edits)
//   - validation per Validate: trimmed non-empty unique content, valid status,
//     optional single-active constraint (deployment choice)
//   - output: {todos: TodoItem[], counts: {pending, inProgress, completed}}
//   - render: "Updated todo list: N pending, N in progress, N completed."
//
// The tool runs as a normal ToolRuntime registration (no approval gate, no
// concurrency flag beyond safe-to-call — dsh uses concurrencySafe too). The
// registry owns the per-session cache; this file owns only the tool surface.

import (
	"context"
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

const toolName = "todo_write"

// Description parts mirror dsh describe() verbatim; the parallel-policy
// clause is the only piece that varies per deployment.
const (
	descriptionHead = "Record and update a structured task list for the current work. Send the ENTIRE " +
		"list every call — it REPLACES the previous list (there are no partial updates, " +
		"no per-item edits). Use it to plan multi-step work and show progress: add one " +
		"todo per concrete step before you start. "

	descriptionParallel = "Mark every todo being actively worked " +
		"on `in_progress` — several at once when work genuinely runs in parallel (e.g. " +
		"concurrent subagents or background commands), one for sequential work; while " +
		"work remains, at least one task should be `in_progress`. "

	descriptionSingle = "Keep AT MOST ONE todo `in_progress` at a " +
		"time; while work remains, exactly one active task should be `in_progress`. "

	descriptionTail = "Mark a todo " +
		"`completed` the moment it is done (do not batch completions), and allow no " +
		"`in_progress` item only once all work is complete. Skip the list for trivial " +
		"single-step tasks. Statuses: `pending` (not started), `in_progress` (being " +
		"worked on now), `completed` (finished)."
)

// composeDescription assembles the tool description per the deployment policy.
func composeDescription(allowParallel bool) string {
	return descriptionHead +
		ternary(allowParallel, descriptionParallel, descriptionSingle) +
		descriptionTail
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// parametersSchema is the JSON Schema for the todo_write input. Mirrors dsh
// `parameters: { todos: { type: 'array', ..., items: { type: 'object',
// additionalProperties: false, properties: { content, status: { enum: [...] }}}}`.
// Go adaptation: we emit the schema verbatim via losslessjson, the same way
// core/tools/jsonschema accepts arrays-of-objects with additionalProperties:false
// (this is in the enforced subset).
var parametersSchema = losslessjson.MustUnmarshal([]byte(`{
  "type": "object",
  "properties": {
    "todos": {
      "type": "array",
      "description": "The COMPLETE task list, replacing any previous list.",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "content": {"type": "string", "description": "What the task is — a short imperative line."},
          "status": {
            "type": "string",
            "enum": ["pending", "in_progress", "completed"],
            "description": "pending (not started) | in_progress (now) | completed (done)."
          }
        },
        "required": ["content", "status"]
      }
    }
  },
  "required": ["todos"],
  "additionalProperties": false
}`))

// outputSchema mirrors dsh's output schema: `todos` array + `counts` object
// with `pending` / `inProgress` / `completed` integer fields.

// Register installs the todo_write tool on the runtime, bound to the plugin's
// fiber. The dsh equivalent (packages/todo/tool-todo/src/index.ts apply())
// does the same — one tool on ctx.tools.
//
// allowParallel is the deployment's explicit policy. The Go side reads it from
// the plugin config map under `allowParallelInProgress` (dsh Config key); the
// default is true (dsh default), matching the official tool description for
// multi-tasking agents.
func Register(ctx *cordis.Context, rt *tools.ToolRuntime, allowParallel bool) error {
	def := &tools.ToolDefinition{
		Name:            toolName,
		Description:     composeDescription(allowParallel),
		Parameters:      parametersSchema,
		ConcurrencySafe: true,
		Execute:         makeExecutor(allowParallel),
		Render:          renderResult,
	}
	dispose, err := rt.Register(def)
	if err != nil {
		return err
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

func makeExecutor(allowParallel bool) func(context.Context, losslessjson.Value, tools.RunContext) (losslessjson.Value, error) {
	return func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
		sess := rc.Session
		if sess == nil {
			// Non-agent caller: dsh throws "todo_write requires an owning
			// agent session". We return an internal error so the runtime
			// shapes it as a tool result with isError:true.
			return nil, fmt.Errorf("todo_write requires an owning agent session")
		}
		raw, err := decodeTodosArg(args)
		if err != nil {
			return map[string]any{"code": "invalid_todo", "message": err.Error()}, nil
		}
		canonical, verr := Validate(raw, allowParallel)
		if verr != nil {
			return map[string]any{"code": verr.Code, "message": verr.Message}, nil
		}

		// Per-session cache + durable commit. The registry keeps a copy of
		// the previous list for the (unused here) delta surface; the tool
		// only needs the new state.
		reg := registryFor(sess)
		reg.Commit(sess, canonical)

		// Return value mirrors dsh execute(): {todos, counts} in camelCase
		// (the Web composer and the model's downstream code depend on it).
		out := map[string]any{
			"todos":  canonicalToWire(canonical),
			"counts": countToWire(Counts(canonical)),
		}
		return out, nil
	}
}

// renderResult produces the model-facing text for the tool output. dsh
// `render: (_args, value) => [{type:'text', text:'Updated todo list: ...'}]`.
func renderResult(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	m, _ := value.(map[string]any)
	counts, _ := m["counts"].(map[string]any)
	pending := asInt(counts["pending"])
	inProgress := asInt(counts["inProgress"])
	completed := asInt(counts["completed"])
	text := fmt.Sprintf("Updated todo list: %d pending, %d in progress, %d completed.",
		pending, inProgress, completed)
	return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
}

// decodeTodosArg reads the model-supplied list. The registry has already
// validated the array shape and the item-level additionalProperties:false,
// so the only thing left is to coerce each entry to TodoItem. Anything else
// (missing `todos`, items missing `content` or `status`) is a model/schema
// failure we surface as invalid_todo.
func decodeTodosArg(args losslessjson.Value) ([]TodoItem, error) {
	m, ok := args.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("todo_write: arguments must be an object")
	}
	rawList, ok := m["todos"]
	if !ok {
		return nil, fmt.Errorf("todo_write: missing `todos` array")
	}
	arr, ok := rawList.([]any)
	if !ok {
		return nil, fmt.Errorf("todo_write: `todos` must be an array")
	}
	out := make([]TodoItem, 0, len(arr))
	for i, e := range arr {
		obj, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("todo_write: item at index %d is not an object", i)
		}
		content, ok := obj["content"].(string)
		if !ok {
			return nil, fmt.Errorf("todo_write: item at index %d has no string `content`", i)
		}
		status, ok := obj["status"].(string)
		if !ok {
			return nil, fmt.Errorf("todo_write: item at index %d has no string `status`", i)
		}
		out = append(out, TodoItem{Content: content, Status: Status(status)})
	}
	return out, nil
}

func canonicalToWire(items []TodoItem) []any {
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = map[string]any{"content": it.Content, "status": string(it.Status)}
	}
	return out
}

func countToWire(c TodoCount) map[string]any {
	return map[string]any{
		"pending":    c.Pending,
		"inProgress": c.InProgress,
		"completed":  c.Completed,
	}
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// registryFor returns the registry attached to sess, creating it on first
// use. Per-session registries live in a package-level map keyed by
// session id; the plugin owns lifecycle (Forget on session disposal).
func registryFor(sess *session.Session) *Registry {
	regMu.Lock()
	r := registries[sess.ID()]
	if r == nil {
		r = NewRegistry()
		registries[sess.ID()] = r
	}
	regMu.Unlock()
	return r
}

// registries is the package-level registry cache. Disposal (Forget) runs from
// the plugin's session/disposed listener; see plugin.go.
var (
	registries = map[string]*Registry{}
	regMu      sync.Mutex
)

// ForgetSession is called by the plugin on session disposal to drop the
// per-session registry. It is safe to call multiple times for the same id.
func ForgetSession(sessionID string) {
	regMu.Lock()
	delete(registries, sessionID)
	regMu.Unlock()
}
