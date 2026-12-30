// Package workflowruntime is the Go port of the dsh workflow script
// runtime (packages/workflow/workflow-ptc/src/{runtime,realm,meta}.ts):
// the script-side API (agent, parallel, pipeline, phase, log) bound to a
// per-run goja realm, ordinary concurrency limits and result
// materialization.
//
// Semantics follow dsh WorkflowExecution verbatim. The implementation is
// Go-shaped:
//
//   - The goroutine running Execution.Run owns the *goja.Runtime and is
//     the run's event loop. goja is not goroutine-safe; nothing else ever
//     touches the VM.
//   - Every agent() call returns a real Promise. Its child runs on its own
//     goroutine (slot acquire → start → await → dispose), then posts the
//     settlement back to the loop over a channel, where the promise is
//     resolved. Concurrency therefore comes from goroutines, and
//     parallel()/pipeline() are dsh's own Promise.all combinators.
//   - Concurrency slots are a buffered channel semaphore; cancellation is
//     the run context, observed by slot waits, child starts and awaits.
//   - Fatal WorkflowErrors are host-minted JS Error objects recognized by
//     identity (a Go-side set), so a script cannot forge or dissolve
//     fatality — the Go analog of dsh's cross-realm `instanceof`.
//
// This package is the ONLY place in go-harness that imports goja.
package workflowruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"

	"go-harness/core/workflow"
)

// Limits are one execution's resource caps (dsh WorkerLimits).
type Limits struct {
	// MaxConcurrentAgents bounds children running at once (FIFO slots).
	MaxConcurrentAgents int
	// MaxTotalAgents is the runaway-loop backstop on agent() starts.
	MaxTotalAgents int
	// MaxItemsPerCall bounds one parallel()/pipeline() call.
	MaxItemsPerCall int
	// SyncTimeout bounds the script's initial synchronous slice.
	SyncTimeout time.Duration
}

func (l Limits) withDefaults() Limits {
	if l.MaxConcurrentAgents <= 0 {
		l.MaxConcurrentAgents = 1
	}
	if l.MaxTotalAgents <= 0 {
		l.MaxTotalAgents = 1000
	}
	if l.MaxItemsPerCall <= 0 {
		l.MaxItemsPerCall = 4096
	}
	if l.SyncTimeout <= 0 {
		l.SyncTimeout = 5 * time.Second
	}
	return l
}

// Outcome is one execution's terminal state (dsh WorkflowResult minus
// the engine-owned fields).
type Outcome struct {
	// Value is the materialized JSON return value (nil for undefined /
	// null or on failure).
	Value any
	// Err is nil on completion; otherwise the failure. A
	// *workflow.WorkflowError carries a machine code (ErrCodeCancelled marks a
	// canceled run); any other error is an ordinary script throw.
	Err error
	// AgentsStarted counts agent() calls that passed the cap check.
	AgentsStarted int
}

// Execution is one script run (dsh WorkflowExecution). Run it once.
type Execution struct {
	vm     *goja.Runtime
	ctx    context.Context
	limits Limits
	sink   EventSink
	port   ChildPort

	// jobs carries work posted by child goroutines; only the loop runs it.
	jobs chan func()
	// done closes when the loop exits so late posts never block.
	done chan struct{}
	// slots is the concurrency semaphore (cap = MaxConcurrentAgents).
	slots chan struct{}

	// Loop-owned state (touched only on the loop goroutine).
	started  int
	phase    string
	inFlight int
	fatal    map[*goja.Object]*workflow.WorkflowError
}

// NewExecution prepares a run. sink receives phase/log/agent lifecycle
// observations (from the loop and from child goroutines — it must be
// goroutine-safe); port starts children.
func NewExecution(ctx context.Context, limits Limits, sink EventSink, port ChildPort) *Execution {
	limits = limits.withDefaults()
	return &Execution{
		vm:     goja.New(),
		ctx:    ctx,
		limits: limits,
		sink:   sink,
		port:   port,
		jobs:   make(chan func(), 64),
		done:   make(chan struct{}),
		slots:  make(chan struct{}, limits.MaxConcurrentAgents),
		fatal:  map[*goja.Object]*workflow.WorkflowError{},
	}
}

// Run executes body (wrapped in dsh's `(async () => {\n…\n})()`) with
// args and returns the terminal outcome. Script failures never panic.
func (e *Execution) Run(body string, args any) (out Outcome) {
	defer close(e.done)
	defer func() { out.AgentsStarted = e.started }()

	if isMetaExportStatement(body) {
		return Outcome{Err: workflow.NewWorkflowError(workflow.ErrCodeScriptParse,
			"workflow meta rides the `meta` request field, not the script: "+
				"remove the `export const meta = {...}` statement from the body")}
	}
	prog, err := goja.Compile("workflow", "(async () => {\n"+body+"\n})()", false)
	if err != nil {
		return Outcome{Err: workflow.NewWorkflowError(workflow.ErrCodeScriptParse,
			"workflow script does not parse: "+err.Error())}
	}
	if err := e.install(args); err != nil {
		return Outcome{Err: err}
	}

	// The initial synchronous slice runs under the vm timeout (dsh
	// runInContext({timeout: syncTimeoutMs})).
	timer := time.AfterFunc(e.limits.SyncTimeout, func() {
		e.vm.Interrupt(fmt.Sprintf("workflow script exceeded the %s synchronous timeout", e.limits.SyncTimeout))
	})
	val, err := e.vm.RunProgram(prog)
	timer.Stop()
	e.vm.ClearInterrupt()
	if err != nil {
		return Outcome{Err: e.thrownError(err)}
	}
	promise, ok := val.Export().(*goja.Promise)
	if !ok {
		return Outcome{Err: workflow.NewWorkflowError(workflow.ErrCodeScriptParse,
			"workflow script body must evaluate to the async wrapper's promise")}
	}

	// Event loop: run posted jobs until the script promise settles.
	for promise.State() == goja.PromiseStatePending {
		if e.inFlight == 0 {
			// Nothing can ever resolve it (e.g. `await new Promise(() => {})`).
			return Outcome{Err: errors.New("workflow script stalled: it awaits a promise that can never settle")}
		}
		select {
		case job := <-e.jobs:
			job()
		case <-e.ctx.Done():
		}
		if e.ctx.Err() != nil {
			// Cancellation decides the outcome even when a child noticed
			// it first and its rejection is already queued.
			return Outcome{Err: workflow.NewWorkflowError(workflow.ErrCodeCancelled, "workflow run canceled")}
		}
	}
	if promise.State() == goja.PromiseStateRejected {
		return Outcome{Err: e.thrownError(promise.Result())}
	}
	res := promise.Result()
	if res == nil || goja.IsUndefined(res) {
		return Outcome{}
	}
	value, err := materializeResult(e.vm, res)
	if err != nil {
		return Outcome{Err: err}
	}
	return Outcome{Value: value}
}

// post hands fn to the loop. Safe from any goroutine; dropped after the
// loop has exited (the run already settled).
func (e *Execution) post(fn func()) {
	select {
	case e.jobs <- fn:
	case <-e.done:
	}
}

// newFatal mints a host WorkflowError as a JS Error object and records
// its identity (dsh `new WorkflowError(msg, code)`; fatal by default).
func (e *Execution) newFatal(we *workflow.WorkflowError) *goja.Object {
	obj, err := e.vm.New(e.vm.Get("Error"), e.vm.ToValue(we.Msg))
	if err != nil {
		obj = e.vm.NewGoError(we)
	}
	_ = obj.Set("name", "WorkflowError")
	_ = obj.Set("code", string(we.Code))
	_ = obj.Set("fatal", true)
	e.fatal[obj] = we
	return obj
}

// isFatal reports whether v is a host-minted fatal WorkflowError (dsh
// isFatalWorkflowError). Identity, not shape: a script-built object
// with the same fields never passes.
func (e *Execution) isFatal(v goja.Value) bool {
	obj, ok := v.(*goja.Object)
	if !ok {
		return false
	}
	_, ok = e.fatal[obj]
	return ok
}

// throwFatal throws a fatal WorkflowError from a synchronous hook.
func (e *Execution) throwFatal(code workflow.WorkflowErrorCode, msg string) {
	panic(e.newFatal(workflow.NewWorkflowError(code, msg)))
}

// thrownError converts a script-level throw (a RunProgram error or a
// rejected script promise) into the outcome error.
func (e *Execution) thrownError(v any) error {
	switch x := v.(type) {
	case *goja.Exception:
		return e.thrownError(x.Value())
	case *goja.InterruptedError:
		return fmt.Errorf("%v", x.Value())
	case *goja.Object:
		if we, ok := e.fatal[x]; ok {
			return we
		}
		return errors.New(renderThrown(x))
	case goja.Value:
		return errors.New(renderThrown(x))
	case error:
		return x
	default:
		return fmt.Errorf("%v", x)
	}
}

// renderThrown renders a thrown value without ever throwing (dsh
// renderThrown): stack, then message, then String().
func renderThrown(v goja.Value) (out string) {
	defer func() {
		if recover() != nil {
			out = "[unrenderable thrown value]"
		}
	}()
	if obj, ok := v.(*goja.Object); ok {
		for _, key := range []string{"stack", "message"} {
			if s := obj.Get(key); s != nil && !goja.IsUndefined(s) && !goja.IsNull(s) {
				if str := strings.TrimSpace(s.String()); str != "" {
					return str
				}
			}
		}
	}
	return v.String()
}

// isMetaExportStatement detects the dsh-flagged authoring slip of
// including `export const meta = ...` in the script body (dsh surfaces a
// pointed SCRIPT_PARSE instead of the wrapper's bare SyntaxError).
func isMetaExportStatement(body string) bool {
	rest, ok := strings.CutPrefix(strings.TrimLeft(body, " \t"), "export")
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), "const")
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), "meta")
	if !ok || rest == "" {
		return false
	}
	c := rest[0]
	return c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9')
}
