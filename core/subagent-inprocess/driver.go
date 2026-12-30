// Package subagentinprocess is the Go port of
// @deepseek-ai/dsh-subagent-in-process-driver plus the spawn/fork
// providers: one shared driver that establishes a one-shot child Agent on
// the same process (fresh for spawn, seeded with the parent's
// completed-turn prefix for fork), drives exactly one turn, and maps the
// session outcome to the subagent seam's terminal vocabulary.
//
// Continuable children never come through here: the continuation manager
// composes and drives them directly.
package subagentinprocess

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/subagent"
	"go-harness/llm/llm"
	"go-harness/util/crypto"
	"go-harness/util/losslessjson"
)

// newSessionID mints a random UUID v4 (dsh SessionId(randomUUID()) — child
// sessions are plain UUIDs).
func newSessionID() string { return crypto.RandomUUID() }

// toStopReason maps a session turn outcome to the subagent seam's terminal
// vocabulary (dsh toStopReason). The Go loop records turn/end reasons as
// plain strings (an existing wire deviation).
func toStopReason(reason string) string {
	switch reason {
	case "completed":
		return subagent.StopReasonCompleted
	case "max-tokens":
		return subagent.StopReasonMaxTokens
	case "cancelled": //nolint:misspell
		return subagent.StopReasonAborted
	case "error":
		return subagent.StopReasonError
	default:
		// A recorded failure still wins over silence: an unnameable reason
		// is reported as failure, never as success.
		return subagent.StopReasonError
	}
}

// prePublicationAbort is the error used when cancellation wins before the
// child publication boundary (dsh prePublicationAbort).
func prePublicationAbort() error {
	return fmt.Errorf("subagent request was aborted before child publication")
}

// attachDescriptorAppend appends the one-shot descriptor inside the
// child's initial turn before its first request (dsh
// attachDescriptorAppend). The listener wraps agent/pre-step: after the
// downstream chain succeeds, the descriptor lands once, between the
// pre-step waterfall and the request/header append.
//
// The listener sees every agent's pre-step (childCtx listeners are not
// agent-scoped in the Go port), so it must only act on its own child:
// with concurrent siblings (a workflow fan-out) an unfiltered listener
// wrote one child's descriptor into whichever sibling stepped first and
// left the others without one.
func attachDescriptorAppend(childCtx *cordis.Context, childID string, descriptor subagent.DescriptorData) (func(), error) {
	appended := false
	return cordis.OnWaterfall(childCtx, agent.PreStepEvent, func(pre *agent.PreStepRequest, next func() (any, error)) (any, error) {
		result, err := next()
		if !appended && err == nil && pre.Agent != nil && pre.Agent.ID() == childID {
			appended = true
			pre.Agent.Session().Append("subagent/descriptor", descriptor)
		}
		return result, err
	})
}

// StartInProcessRun establishes and drives one in-process one-shot child
// (dsh startInProcessRun). Fulfillment means the agent is already
// published in the registry and transfers its turn, cancellation, and
// disposal work through the returned run. Rejection means the creation
// transaction reached quiescence without publishing a child.
func StartInProcessRun(ctx *cordis.Context, req *subagent.ResolvedStartRequest, seed []session.Event) (*subagent.Run, error) {
	if err := subagent.AssertMaxDepth(req.MaxDepth); err != nil {
		return nil, err
	}
	if req.Signal != nil {
		select {
		case <-req.Signal.Done():
			return nil, prePublicationAbort()
		default:
		}
	}
	parent := req.Parent
	childDepth, err := subagent.ResolveChildDepth(parent, req.MaxDepth)
	if err != nil {
		return nil, err
	}
	childID := newSessionID()
	boundary := len(seed)

	// 捕获先于任何 await：父稍后的切换属于父的未来，不属于这个子。
	inherited := subagent.CaptureDelegatedPolicyOverrides(ctx, parent)

	var structured *structuredAttachment
	opts := subagent.ResolveChildAgentOptions(parent, req.AgentOptions, childDepth)
	opts.ID = childID
	// parent may be nil for calls coming from the workflow / ralph
	// tools (the tool runtime does not currently inject an agent).
	// Empty ParentSession produces a top-level origin without explicit
	// lineage (matches ChildSessionMeta nil handling).
	if parent != nil {
		opts.ParentSession = parent.ID()
	}
	opts.Origin = "subagent"
	opts.Seed = seed
	// one-shot 的 seed 全部是继承前缀（descriptor 由 pre-step 监听器
	// 回合内追加）。
	opts.SeedLineage = len(seed)
	opts.Signal = req.Signal
	opts.Setup = func(childCtx *cordis.Context, child agent.Agent) (func() error, error) {
		subagent.AppendDelegatedPolicyOverrides(child.Session(), inherited)
		overlays, _ := subagent.BuildChildComposition(childCtx, subagent.ChildComposition{
			Persona:    req.Persona,
			ToolFilter: req.ToolFilter,
		})
		if err != nil {
			return nil, err
		}
		if req.OutputSchema != nil {
			structured, err = attachStructuredRuntime(childCtx, child.ID(), req.OutputSchema, &overlays)
			if err != nil {
				return nil, err
			}
		}
		fa, ok := child.(agent.FollowupAgent)
		if !ok {
			return nil, fmt.Errorf("subagent-inprocess: child agent does not support scoped composition")
		}
		if err = fa.SetOverlays(overlays); err != nil {
			return nil, err
		}
		disposeDescriptor, err := attachDescriptorAppend(childCtx, child.ID(), req.Descriptor)
		if err != nil {
			return nil, err
		}
		return func() error {
			disposeDescriptor()
			if structured != nil {
				structured.dispose()
			}
			return nil
		}, nil
	}

	// 服务从 ctx（provider 注册上下文）解析：parent.Ctx() 是 agent 隔离
	// 作用域，IsolateShared("agents") 遮断了 agents 服务本身。
	registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		return nil, fmt.Errorf("subagent-inprocess: agents service missing")
	}
	child, err := registry.CreateWith(ctx, opts)
	if err != nil {
		return nil, err
	}
	return drivePublishedRun(registry, child, req.Signal, req.Prompt, childID, boundary, structured), nil
}

// drivePublishedRun wraps a published child in the single run lifecycle
// that owns signal handoff, one turn, result settlement, and quiescent
// disposal (dsh drivePublishedRun).
func drivePublishedRun(
	registry *agent.AgentRegistry,
	child agent.Agent,
	signal context.Context,
	prompt []llm.ContentBlock,
	childID string,
	boundary int,
	structured *structuredAttachment,
) *subagent.Run {
	flags := &runFlags{}
	if signal != nil {
		// 发布后的取消 = 取消回合（dispose 语义：已认领工作不回填）。
		context.AfterFunc(signal, func() {
			flags.mu.Lock()
			if !flags.canceled {
				flags.canceled = true
				_ = child.Cancel()
			}
			flags.mu.Unlock()
		})
	}

	done := make(chan struct{})
	var (
		resMu sync.Mutex
		res   subagent.Result
	)
	go func() {
		defer close(done)
		flags.mu.Lock()
		canceled := flags.canceled
		flags.mu.Unlock()
		if !canceled {
			msg := llm.NewMessage(llm.RoleUser, prompt, llm.Source{Kind: llm.SourceUser})
			_ = child.Send(msg)
			<-child.WhenIdle()
		}
		result := readResult(child, boundary, flags.canceled, structured)
		resMu.Lock()
		res = result
		resMu.Unlock()
	}()

	waitResult := func() subagent.Result {
		<-done
		resMu.Lock()
		defer resMu.Unlock()
		return res
	}

	var disposeOnce sync.Once
	dispose := func() error {
		var err error
		disposeOnce.Do(func() {
			flags.mu.Lock()
			flags.canceled = true
			flags.mu.Unlock()
			// 取消 → 等结果落定 → 从注册表处置（运行 setup disposers）。
			_ = child.Cancel()
			<-done
			derr := registry.Dispose(childID)
			// 注册表已处置（并发释放）不是错误：dispose 幂等。
			if derr != nil && derr.Error() != fmt.Sprintf("agents: unknown agent %q", childID) {
				err = derr
			}
		})
		return err
	}

	return &subagent.Run{
		ID:         childID,
		LocalAgent: child,
		Result:     waitResult,
		Done:       done,
		Dispose:    dispose,
	}
}

// runFlags is the shared cancellation state of one run (the signal watcher
// and the result goroutine both race it).
type runFlags struct {
	mu       sync.Mutex
	canceled bool
}

// readResult reads one settled child's result from events after its
// activation boundary (dsh readResult).
func readResult(child agent.Agent, boundary int, canceled bool, structured *structuredAttachment) subagent.Result {
	own := child.Session().Events()[boundary:]
	recorded := ""
	for i := len(own) - 1; i >= 0; i-- {
		if own[i].Type != "turn/end" {
			continue
		}
		var d struct {
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		}
		if decode(own[i], &d) {
			recorded = d.Reason.Kind
		}
		break
	}
	output := subagent.FinalAssistantOutput(own)
	if output == nil {
		output = []llm.ContentBlock{}
	}
	stop := toStopReason(recorded)
	// 处置可能在任何回合记账前拆掉所有者（TS: disposed 语义）；取消且未
	// 记账 completed 时按 aborted 报告。
	if canceled && stop != subagent.StopReasonCompleted {
		stop = subagent.StopReasonAborted
	}
	result := subagent.Result{Output: output, StopReason: stop}
	if structured != nil {
		if captured := structured.capturedValue(); captured != nil {
			result.Structured = captured
			return result
		}
		if stop == subagent.StopReasonCompleted {
			if canceled {
				result.StopReason = subagent.StopReasonAborted
			} else {
				result.StopReason = subagent.StopReasonError
			}
		}
	}
	return result
}

// decode unmarshals one event's data into v (losslessly).
func decode(ev session.Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// newMessageID mints a message id (the loop's genID shape, kept local).
