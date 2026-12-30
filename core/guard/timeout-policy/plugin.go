// Package timeoutpolicy is the Go port of
// @deepseek-ai/dsh-tool-call-timeout-policy: a cooperative per-call deadline
// enforced on tools that declare `TimeoutMs` on their ToolDefinition.
//
// The wrapper arms a context.WithTimeout on the dispatched call's signal so
// cancellation-aware tools abort promptly; if our own timer fires before the
// tool settles, the post-execute waterfall replaces the result with a
// structured `TOOL_TIMEOUT` error so the model can react. A tool that
// ignores or never honors cancellation keeps the caller waiting — the
// deadline only notifies.
//
// Two hooks collaborate (the go-harness waterfall splits pre-execute /
// execute / post-execute, so the wrapper can't observe the body inside one
// listener):
//  1. tools/execute swaps Input.Signal with the derived deadline context.
//  2. tools/post-execute checks wall-clock elapsed; if it exceeds the
//     budget, replaces Result with TOOL_TIMEOUT and restores the original
//     signal so downstream listeners see the caller's own context.
package timeoutpolicy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// PluginName is the cordis plugin name (dsh: 'timeout-policy').
const PluginName = "timeout-policy"

// ToolTimeoutCode is the structured error code (dsh TOOL_TIMEOUT).
const ToolTimeoutCode = "TOOL_TIMEOUT"

// Plugin is the registered Plugin (dsh: name + inject ['tools']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools"},
		Apply:  applyPlugin,
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// callState hangs off the request side via a sync.Map keyed by CallID so
// the post-execute listener can find the derived context after the body
// runs. Cleared at post-execute to avoid leaking entries across calls.
type callState struct {
	upstream  context.Context
	derived   context.Context
	timeoutMs int
	bodyStart time.Time
	cancel    context.CancelFunc
}

func applyPlugin(ctx *cordis.Context, _ any) error {
	rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("timeout-policy: tools service missing")
	}
	states := newCallStates()

	// 1. ExecuteEvent: arm the deadline and swap the signal so the body
	// sees it. The cancellation runs when post-execute cleans up.
	disposeExec, err := cordis.OnWaterfall(ctx, tools.ExecuteEvent, func(req *tools.ExecuteRequest, next func() (any, error)) (any, error) {
		def, ok := rt.Get(req.Input.Name)
		if !ok || def == nil || def.TimeoutMs <= 0 {
			return next()
		}
		upstream := req.Input.Signal
		if upstream == nil {
			upstream = context.Background()
		}
		derived, cancel := context.WithTimeout(upstream, time.Duration(def.TimeoutMs)*time.Millisecond)
		req.Input.Signal = derived
		states.put(req.Input.CallID, &callState{
			upstream:  upstream,
			derived:   derived,
			timeoutMs: def.TimeoutMs,
			bodyStart: time.Now(),
			cancel:    cancel,
		})
		return next()
	})
	if err != nil {
		return err
	}

	// 2. PostExecuteEvent: check wall-clock elapsed and replace Result
	// with a structured TOOL_TIMEOUT if our budget won. Restore the
	// caller's signal so downstream listeners never see our timeout.
	disposePost, postErr := cordis.OnWaterfall(ctx, tools.PostExecuteEvent, func(post *tools.PostExecuteRequest, next func() (any, error)) (any, error) {
		st := states.pop(post.Input.CallID)
		result, err := next()
		if st != nil && st.cancel != nil {
			defer st.cancel()
		}
		if st != nil {
			defer func() {
				if post.Input.Signal == st.derived {
					post.Input.Signal = st.upstream
				}
			}()
			if time.Since(st.bodyStart) >= time.Duration(st.timeoutMs)*time.Millisecond {
				res := timeoutResult(st.timeoutMs)
				res.CallID = post.Input.CallID
				res.Name = post.Input.Name
				post.Result = res
				return result, err
			}
		}
		return result, err
	})
	if postErr != nil {
		disposeExec()
		return postErr
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			disposeExec()
			disposePost()
			return nil
		}, nil
	})
}

// timeoutResult builds the structured TOOL_TIMEOUT error result (dsh
// toolTimeoutResult).
func timeoutResult(timeoutMs int) tools.ExecutionResult {
	msg := fmt.Sprintf("tool call timed out after %dms", timeoutMs)
	return tools.ExecutionResult{
		IsError: true,
		Error:   msg,
		Content: []llm.ContentBlock{llm.NewTextBlock("Error: " + msg)},
	}
}

// callStates is a tiny wrapper around sync.Map for the per-call timeout
// state. CallIDs are unique per dispatched tool call (dsh: each call has
// its own), so entries are short-lived.
type callStates struct {
	m sync.Map // string → *callState
}

func newCallStates() *callStates { return &callStates{} }

func (s *callStates) put(callID string, st *callState) {
	s.m.Store(callID, st)
}

func (s *callStates) pop(callID string) *callState {
	v, ok := s.m.LoadAndDelete(callID)
	if !ok {
		return nil
	}
	return v.(*callState)
}
