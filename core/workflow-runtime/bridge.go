package workflowruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/dop251/goja"

	"go-harness/core/subagent"
	"go-harness/core/tools"
	"go-harness/core/workflow"
	"go-harness/util/losslessjson"
)

// AgentStartRequest is one agent() call's validated request (dsh
// startAgent input).
type AgentStartRequest struct {
	Prompt   string
	Label    string
	Phase    string
	Schema   any // a subset-checked object JSON schema, or nil
	Provider string
	Model    string
}

// ChildResult is a settled child run (dsh SubagentResult as seen by the
// workflow runtime).
type ChildResult struct {
	// StopReason is the child's terminal reason; only "completed" counts
	// as success.
	StopReason string
	// Text is the child's final output text blocks joined (the
	// non-schema agent() result).
	Text string
	// Structured is the captured value when a schema was requested; nil
	// when the child never recorded one.
	Structured losslessjson.Value
}

// ChildHandle is one started child (dsh ChildHandle).
type ChildHandle interface {
	// ID is the child session id (workflow/agent-* childId).
	ID() string
	// Await blocks until the child settles. An error is an
	// infrastructure fault (or ctx cancellation), not a failed child.
	Await(ctx context.Context) (ChildResult, error)
	// Dispose cancels remaining work and releases the child. Idempotent.
	Dispose()
}

// ChildPort is the host seam agent() reaches (dsh ChildPort.startAgent).
// StartAgent runs on a child goroutine, never on the loop.
type ChildPort interface {
	StartAgent(ctx context.Context, req AgentStartRequest) (ChildHandle, error)
}

// EventSink receives the run's observations (dsh ExecutionObserver).
// Agent events arrive from child goroutines, so implementations must be
// goroutine-safe.
type EventSink interface {
	OnPhase(title string)
	OnLog(message string)
	OnAgentStart(seq int, label, phase, childID string)
	OnAgentEnd(seq int, label, phase, childID string, outcome workflow.WorkflowAgentOutcome)
}

// combinatorsSource is dsh's parallel()/pipeline() verbatim, closed over
// host primitives so a script cannot reach or replace them: isFatal (host
// identity check), fail (throws a host WorkflowError) and the item cap.
const combinatorsSource = `(function (isFatal, fail, maxItems) {
  function assertItemCap(length, hook) {
    if (length > maxItems) {
      fail('ITEM_CAP', hook + ' received ' + length + ' items — over the per-call cap (' + maxItems + '); split the work or raise maxItemsPerCall in the engine config')
    }
  }
  async function parallel(rawThunks) {
    if (!Array.isArray(rawThunks)) fail('INVALID_ARGUMENT', 'parallel() requires an array of zero-argument functions')
    assertItemCap(rawThunks.length, 'parallel()')
    const thunks = rawThunks.map(function (thunk, index) {
      if (typeof thunk !== 'function') fail('INVALID_ARGUMENT', 'parallel() item ' + index + ' is not a function')
      return thunk
    })
    return Promise.all(thunks.map(async function (thunk) {
      try {
        return await thunk()
      } catch (error) {
        if (isFatal(error)) throw error
        return null
      }
    }))
  }
  async function pipeline(rawItems, ...rawStages) {
    if (!Array.isArray(rawItems)) fail('INVALID_ARGUMENT', 'pipeline() requires an items array')
    assertItemCap(rawItems.length, 'pipeline()')
    if (rawStages.length === 0) fail('INVALID_ARGUMENT', 'pipeline() requires at least one stage function')
    const stages = rawStages.map(function (stage, index) {
      if (typeof stage !== 'function') fail('INVALID_ARGUMENT', 'pipeline() stage ' + index + ' is not a function')
      return stage
    })
    return Promise.all(rawItems.map(async function (item, index) {
      let value = item
      try {
        for (const stage of stages) {
          value = await stage(value, item, index)
        }
        return value
      } catch (error) {
        if (isFatal(error)) throw error
        return null
      }
    }))
  }
  return { parallel: Object.freeze(parallel), pipeline: Object.freeze(pipeline) }
})`

// install binds args and the five hooks into the realm.
func (e *Execution) install(args any) error {
	vm := e.vm
	if err := vm.Set("args", vm.ToValue(args)); err != nil {
		return fmt.Errorf("workflow-runtime: set args: %w", err)
	}
	factory, err := vm.RunString(combinatorsSource)
	if err != nil {
		return fmt.Errorf("workflow-runtime: compile combinators: %w", err)
	}
	build, _ := goja.AssertFunction(factory)
	isFatal := func(call goja.FunctionCall) goja.Value { return vm.ToValue(e.isFatal(call.Argument(0))) }
	fail := func(call goja.FunctionCall) goja.Value {
		e.throwFatal(workflow.WorkflowErrorCode(call.Argument(0).String()), call.Argument(1).String())
		return nil
	}
	combinators, err := build(goja.Undefined(), vm.ToValue(isFatal), vm.ToValue(fail), vm.ToValue(e.limits.MaxItemsPerCall))
	if err != nil {
		return fmt.Errorf("workflow-runtime: build combinators: %w", err)
	}
	obj := combinators.ToObject(vm)
	for name, v := range map[string]goja.Value{
		"agent":    vm.ToValue(e.agentHook),
		"parallel": obj.Get("parallel"),
		"pipeline": obj.Get("pipeline"),
		"phase":    vm.ToValue(e.phaseHook),
		"log":      vm.ToValue(e.logHook),
	} {
		if err := vm.Set(name, v); err != nil {
			return fmt.Errorf("workflow-runtime: bind %s: %w", name, err)
		}
	}
	return nil
}

// phaseHook is `phase(title)`: sets the default phase for later agent()
// calls and notifies observers.
func (e *Execution) phaseHook(call goja.FunctionCall) goja.Value {
	title, ok := call.Argument(0).Export().(string)
	if !ok || title == "" {
		e.throwFatal(workflow.ErrCodeInvalidArgument, "phase() requires a non-empty title string")
	}
	e.phase = title
	e.sink.OnPhase(title)
	return goja.Undefined()
}

// logHook is `log(message)`: narration to observers.
func (e *Execution) logHook(call goja.FunctionCall) goja.Value {
	msg, ok := call.Argument(0).Export().(string)
	if !ok {
		e.throwFatal(workflow.ErrCodeInvalidArgument, "log() requires a message string")
	}
	e.sink.OnLog(msg)
	return goja.Undefined()
}

// childSettlement is what a child goroutine reports back to the loop.
type childSettlement struct {
	value losslessjson.Value // structured value, text string, or nil (failed child)
	fatal *workflow.WorkflowError
}

// agentHook is `agent(prompt, opts)` (dsh WorkflowExecution.agent). It
// is async in dsh, so every failure — including argument validation —
// is a rejection of the returned promise, never a synchronous throw.
func (e *Execution) agentHook(call goja.FunctionCall) goja.Value {
	promise, resolve, reject := e.vm.NewPromise()
	fail := func(we *workflow.WorkflowError) goja.Value {
		_ = reject(e.newFatal(we))
		return e.vm.ToValue(promise)
	}

	prompt, ok := call.Argument(0).Export().(string)
	if !ok || prompt == "" {
		return fail(workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument, "agent() requires a non-empty prompt string"))
	}
	req, err := e.readAgentOptions(call.Argument(1))
	if err != nil {
		var we *workflow.WorkflowError
		if !errors.As(err, &we) {
			we = workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument, err.Error())
		}
		return fail(we)
	}
	if e.started >= e.limits.MaxTotalAgents {
		return fail(workflow.NewWorkflowError(workflow.ErrCodeAgentCap, fmt.Sprintf(
			"this run reached its total agent cap (%d) — a runaway-loop backstop; raise the applicable maxTotalAgents limit if the scale is intentional",
			e.limits.MaxTotalAgents)))
	}
	e.started++
	seq := e.started
	req.Prompt = prompt
	if req.Label == "" {
		req.Label = defaultLabel(prompt)
	}
	if req.Phase == "" {
		req.Phase = e.phase
	}

	e.inFlight++
	go func() {
		s := e.runChild(seq, req)
		e.post(func() {
			e.inFlight--
			if s.fatal != nil {
				_ = reject(e.newFatal(s.fatal))
				return
			}
			v, err := e.toJS(s.value)
			if err != nil {
				_ = reject(e.newFatal(workflow.NewWorkflowError(workflow.ErrCodeAgentResult, err.Error())))
				return
			}
			_ = resolve(v)
		})
	}()
	return e.vm.ToValue(promise)
}

// runChild runs one child to settlement on its own goroutine: FIFO slot,
// start, agent-start, await, agent-end, dispose, release (dsh agent()).
func (e *Execution) runChild(seq int, req AgentStartRequest) childSettlement {
	select {
	case e.slots <- struct{}{}:
	case <-e.ctx.Done():
		return childSettlement{fatal: workflow.NewWorkflowError(workflow.ErrCodeCancelled, "workflow run canceled")}
	}
	defer func() { <-e.slots }()

	run, err := e.port.StartAgent(e.ctx, req)
	if err != nil {
		return childSettlement{fatal: workflow.NewWorkflowError(workflow.ErrCodeAgentStart,
			"agent() could not start a child: "+err.Error())}
	}
	defer run.Dispose()
	id := run.ID()
	e.sink.OnAgentStart(seq, req.Label, req.Phase, id)

	result, err := run.Await(e.ctx)
	if err != nil && errors.Is(err, e.ctx.Err()) {
		// The run was canceled under the child: that is the run's
		// outcome, not an infrastructure fault.
		e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeCancelled)
		return childSettlement{fatal: workflow.NewWorkflowError(workflow.ErrCodeCancelled, "workflow run canceled")}
	}
	if err != nil {
		// A rejected result is an infrastructure fault, not a failed
		// child: pair the lifecycle, then propagate fatally.
		e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeFailed)
		return childSettlement{fatal: workflow.NewWorkflowError(workflow.ErrCodeAgentResult,
			"child agent run failed: "+err.Error())}
	}
	switch result.StopReason {
	case subagent.StopReasonCompleted:
		// Continue with output validation below.
	case subagent.StopReasonAborted:
		e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeCancelled)
		return childSettlement{}
	default:
		e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeFailed)
		return childSettlement{}
	}
	if req.Schema != nil {
		// The provider honored the schema (capability-gated at start), so
		// a completed run without a structured value is a child failure.
		if result.Structured == nil {
			e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeFailed)
			return childSettlement{}
		}
		e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeCompleted)
		return childSettlement{value: result.Structured}
	}
	e.sink.OnAgentEnd(seq, req.Label, req.Phase, id, workflow.AgentOutcomeCompleted)
	return childSettlement{value: result.Text}
}

// toJS converts a child value into a plain realm value. Structured
// values are lossless JSON (json.Number etc.), so they cross through
// JSON.parse rather than goja's reflection wrappers.
func (e *Execution) toJS(v losslessjson.Value) (goja.Value, error) {
	switch x := v.(type) {
	case nil:
		return goja.Null(), nil
	case string:
		return e.vm.ToValue(x), nil
	}
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("child result is not JSON: %w", err)
	}
	parse, _ := goja.AssertFunction(e.vm.Get("JSON").ToObject(e.vm).Get("parse"))
	return parse(goja.Undefined(), e.vm.ToValue(string(raw)))
}

// readAgentOptions materializes and validates the agent() options bag
// (dsh readAgentOptions).
func (e *Execution) readAgentOptions(raw goja.Value) (AgentStartRequest, error) {
	var req AgentStartRequest
	if raw == nil || goja.IsUndefined(raw) {
		return req, nil
	}
	exported, err := materializeResult(e.vm, raw)
	if err != nil {
		return req, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument, "agent() options must be plain JSON data — "+err.Error())
	}
	opts, ok := exported.(map[string]any)
	if !ok {
		return req, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument, "agent() options must be an object")
	}
	for k := range opts {
		switch k {
		case "label", "phase", "schema", "provider", "model":
		case "effort", "isolation", "agentType":
			return req, workflow.NewWorkflowError(workflow.ErrCodeUnsupportedOption, fmt.Sprintf(
				"agent() option %q is deferred and not supported by this engine (supported: label, phase, schema, provider, model)", k))
		default:
			return req, workflow.NewWorkflowError(workflow.ErrCodeUnsupportedOption, fmt.Sprintf(
				"agent() option %q is not recognized (supported: label, phase, schema, provider, model)", k))
		}
	}
	for _, k := range []string{"label", "phase", "provider", "model"} {
		if v, present := opts[k]; present && v != nil {
			s, ok := v.(string)
			if !ok {
				return req, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument, fmt.Sprintf("agent() option %q must be a string", k))
			}
			switch k {
			case "label":
				req.Label = s
			case "phase":
				req.Phase = s
			case "provider":
				req.Provider = s
			case "model":
				req.Model = s
			}
		}
	}
	if schema, present := opts["schema"]; present && schema != nil {
		if err := tools.AssertObjectJsonSchema(schema); err != nil {
			return req, workflow.NewWorkflowError(workflow.ErrCodeUnsupportedSchema,
				"agent() schema is outside the supported subset — "+err.Error())
		}
		req.Schema = schema
	}
	return req, nil
}

// defaultLabel derives a display label from the prompt's first line
// (dsh defaultLabel: up to 48 characters, else 47 + "…").
func defaultLabel(prompt string) string {
	for i, r := range prompt {
		if r == '\n' {
			prompt = prompt[:i]
			break
		}
	}
	runes := []rune(prompt)
	if len(runes) <= 48 {
		return prompt
	}
	return string(runes[:47]) + "…"
}
