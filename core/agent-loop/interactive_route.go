package agentloop

import (
	"context"

	"go-harness/core/agent"
	agentdefaultmodel "go-harness/core/agent-default-model"
	"go-harness/llm/llm"
	"gocordis/cordis"
)

// Only a route stop may advance the remaining queue after an error.
// A user interrupt, disposal or tool failure retains its normal semantics.
type routeStop struct{ reason string }

func (e *routeStop) Error() string { return e.reason }

func expectedRoute(m llm.Message) agent.ModelSelection {
	if m.Source.Kind != llm.SourceUser {
		return agent.ModelSelection{}
	}
	p, _ := m.Source.Metadata["expectedProvider"].(string)
	id, _ := m.Source.Metadata["expectedModel"].(string)
	return agent.ModelSelection{Provider: p, Model: id}
}

func sameRoute(a, b agent.ModelSelection) bool { return a.Provider == b.Provider && a.Model == b.Model }

func (a *ReactLoopAgent) holdMessages(messages []llm.Message) {
	if len(messages) > 0 {
		a.splice(InboxHeld, -1, 0, messages, false)
	}
}

// Preparation failed before committing any user content. Only guarded
// prompts support explicit recovery; legacy inputs retain their old semantics.
func (a *ReactLoopAgent) holdProtected(batch []llm.Message) {
	var held []llm.Message
	for _, m := range batch {
		if expectedRoute(m).Provider != "" {
			held = append(held, m)
		}
	}
	a.holdMessages(held)
}

func (a *ReactLoopAgent) drainPending(preserve bool) {
	batch := a.clearInbox()
	if preserve {
		a.holdProtected(batch)
	}
	for _, m := range batch {
		if !preserve || expectedRoute(m).Provider == "" {
			a.emitInboxDiscarded(m)
		}
	}
}

// Split before any pre-step observers see the batch. Steers for the newly
// selected model start a fresh turn instead of continuing a prior tool loop.
func (a *ReactLoopAgent) splitRoutes(batch []llm.Message, expected *agent.ModelSelection) ([]llm.Message, error) {
	var live agent.ModelSelection
	if a.selection != nil {
		live = a.selection.Current()
	}
	var ready, held []llm.Message
	for _, m := range batch {
		want := expectedRoute(m)
		if want.Provider != "" || want.Model != "" {
			if !sameRoute(want, live) {
				held = append(held, m)
				continue
			}
			if expected.Provider == "" {
				*expected = want
			}
		}
		ready = append(ready, m)
	}
	a.holdMessages(held)
	if expected.Provider != "" && !sameRoute(*expected, live) {
		a.restoreClaimed(ready, nil)
		return nil, a.routeStop("模型已变化")
	}
	if len(ready) == 0 && len(held) > 0 {
		return nil, a.routeStop("模型已变化")
	}
	return ready, nil
}

func (a *ReactLoopAgent) routeStop(reason string) error {
	if a.step > 1 {
		return &routeStop{"前一步已请求模型，工具可能已执行。" + reason + "，已停止续步。请核对执行记录再决定如何继续，避免重复操作。"}
	}
	return &routeStop{reason + "，消息未发送，请检查待确认消息。"}
}

func (a *ReactLoopAgent) confirmRoute(ctx context.Context, batch []llm.Message, expected *agent.ModelSelection) error {
	if expected.Provider == "" {
		return nil
	}
	if ctx.Err() != nil {
		a.restoreClaimed(batch, nil)
		return &stepError{Cause: context.Canceled}
	}
	dm, _ := cordis.GetAs[*agentdefaultmodel.Service](a.actx, agentdefaultmodel.ServiceName)
	err := a.llmrt.CheckInteractiveModel(ctx, expected.Provider, expected.Model, dm.Configured(expected.Provider, expected.Model))
	live := a.selection.Current()
	if err == nil && sameRoute(live, *expected) {
		*expected = live
		return nil
	}
	var held, other []llm.Message
	for _, m := range batch {
		if expectedRoute(m).Provider != "" {
			held = append(held, m)
		} else {
			other = append(other, m)
		}
	}
	a.holdMessages(held)
	a.restoreClaimed(other, nil)
	if err != nil {
		return a.routeStop(err.Error())
	}
	return a.routeStop("模型已变化")
}
