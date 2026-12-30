package agentloop

// Durable agent inbox (dsh packages/core/agent-loop/src/inbox.ts).
//
// Every mutation of the two pending lists — next-turn (Send / Followup) and
// next-step (Steer) — is recorded as one `agent/inbox/spliced` session event
// carrying dsh's normalized splice {target, start, removedCount?, inserted,
// outcome?}. The `inbox` projection folds those events into
// {"next-turn": [...], "next-step": [...]}: the 0.1.7 browser queue (queued
// rows with edit / remove / steer, Cmd/Ctrl+Enter steer-all) reads only that
// projection, and a resumed agent rebuilds its lists from the same fold.
//
// The in-memory lists stay the runtime source of truth (read under a.mu);
// spliceMu orders mutations, and the recorded splices drain into the session
// log in mutation order outside every agent lock, so a session listener that
// re-enters Send / Steer cannot deadlock the loop.

import (
	"encoding/json"
	"fmt"
	"slices"

	sessionproj "go-harness/core/session-projection"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// InboxSplicedEvent is the durable inbox mutation event (dsh
// SessionEventMap['agent/inbox/spliced']).
const InboxSplicedEvent = "agent/inbox/spliced"

// InboxProjectionKey is the projection key the browser reads.
const InboxProjectionKey = "inbox"

// Inbox targets (dsh InboxTarget).
const (
	InboxNextTurn = "next-turn"
	InboxNextStep = "next-step"
	// Held messages are not runnable. Only explicit confirmation moves
	// one back to next-turn, with the same content and RPC identity.
	InboxHeld = "route-held"
)

// InboxSplice is the agent/inbox/spliced payload. RemovedCount is omitted
// when nothing was removed; Outcome is "canceled" when removed messages were
// discarded rather than claimed (remove / replace / clear).
type InboxSplice struct {
	Target       string        `json:"target"`
	Start        int           `json:"start"`
	RemovedCount int           `json:"removedCount,omitempty"`
	Inserted     []llm.Message `json:"inserted"`
	Outcome      string        `json:"outcome,omitempty"`
}

// InboxState is the inbox projection state and wire view (dsh InboxState).
type InboxState struct {
	NextTurn []llm.Message `json:"next-turn"`
	Held     []llm.Message `json:"route-held,omitempty"`
	NextStep []llm.Message `json:"next-step"`
}

// applySplice validates one splice against the state and returns the next
// state (dsh inboxProjectionDefinition.apply). Invalid history is rejected.
func (s InboxState) applySplice(sp InboxSplice) (InboxState, error) {
	var list []llm.Message
	switch sp.Target {
	case InboxNextTurn:
		list = s.NextTurn
	case InboxNextStep:
		list = s.NextStep
	case InboxHeld:
		list = s.Held
	default:
		return s, fmt.Errorf("invalid inbox target %q", sp.Target)
	}
	if sp.Start < 0 || sp.Start > len(list) || sp.RemovedCount < 0 || sp.Start+sp.RemovedCount > len(list) {
		return s, fmt.Errorf("invalid inbox splice")
	}
	next := make([]llm.Message, 0, len(list)-sp.RemovedCount+len(sp.Inserted))
	next = append(next, list[:sp.Start]...)
	next = append(next, sp.Inserted...)
	next = append(next, list[sp.Start+sp.RemovedCount:]...)
	out := s
	switch sp.Target {
	case InboxHeld:
		out.Held = next
	case InboxNextStep:
		out.NextStep = next
	case InboxNextTurn:
		out.NextTurn = next
		out.Held = withoutRetried(out.Held, sp.Inserted)
	}
	seen := make(map[string]struct{}, len(out.NextTurn)+len(out.NextStep))
	for _, m := range append(append([]llm.Message(nil), out.NextTurn...), out.NextStep...) {
		if _, dup := seen[m.ID]; dup {
			return s, fmt.Errorf("message %q is already pending", m.ID)
		}
		seen[m.ID] = struct{}{}
	}
	return out, nil
}

// decodeInboxSplice reads an agent/inbox/spliced event's data.
func decodeInboxSplice(ev session.Event) (InboxSplice, bool) {
	var sp InboxSplice
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return sp, false
	}
	return sp, json.Unmarshal(raw, &sp) == nil
}

// coerceInboxState accepts the live state value or a checkpoint-restored
// plain-JSON value.
func coerceInboxState(state any) InboxState {
	switch s := state.(type) {
	case InboxState:
		return s
	case nil:
		return InboxState{}
	default:
		var out InboxState
		if raw, err := json.Marshal(s); err == nil {
			_ = json.Unmarshal(raw, &out)
		}
		return out
	}
}

func foldInboxWithIDs(events []session.Event, ids map[string]bool) InboxState {
	var st InboxState
	for _, ev := range events {
		if ev.Type != InboxSplicedEvent {
			continue
		}
		if sp, ok := decodeInboxSplice(ev); ok {
			if next, err := st.applySplice(sp); err == nil {
				st = next
				if ids != nil {
					for _, m := range sp.Inserted {
						if m.Source.RpcID != "" && expectedRoute(m).Provider != "" {
							ids[m.Source.RpcID] = true
						}
					}
				}
			}
		}
	}
	return st
}

// InboxProjectionDefinition is the `inbox` projection (dsh
// inboxProjectionDefinition). Register it wherever session projections are
// served to the browser.
func InboxProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          InboxProjectionKey,
		StateVersion: 2,
		Init: func(_ session.Header) any {
			return InboxState{}
		},
		Apply: func(state any, ev session.Event) any {
			if ev.Type != InboxSplicedEvent {
				return state
			}
			cur := coerceInboxState(state)
			sp, ok := decodeInboxSplice(ev)
			if !ok {
				return state
			}
			next, err := cur.applySplice(sp)
			if err != nil {
				return state
			}
			return next
		},
		View: func(state any) any {
			s := coerceInboxState(state)
			turn, step := s.NextTurn, s.NextStep
			if turn == nil {
				turn = []llm.Message{}
			}
			if step == nil {
				step = []llm.Message{}
			}
			view := map[string]any{InboxNextTurn: turn, InboxNextStep: step}
			if len(s.Held) > 0 {
				view[InboxHeld] = s.Held
			}
			return view
		},
	}
}

// spliceLocked applies one normalized splice to the live lists and queues
// its durable record. The caller holds spliceMu and NOT a.mu; start < 0 or
// beyond the list means "at the end". canceled marks removed messages as
// discarded (dsh outcome 'canceled'). Returns the removed messages.
func (a *ReactLoopAgent) spliceLocked(target string, start, deleteCount int, inserted []llm.Message, canceled bool) []llm.Message {
	a.mu.Lock()
	list := &a.inbox
	switch target {
	case InboxNextStep:
		list = &a.nextStep
	case InboxHeld:
		list = &a.held
	case InboxNextTurn:
		a.held = withoutRetried(a.held, inserted)
	}
	cur := *list
	if start < 0 || start > len(cur) {
		start = len(cur)
	}
	if deleteCount < 0 {
		deleteCount = 0
	}
	if deleteCount > len(cur)-start {
		deleteCount = len(cur) - start
	}
	if deleteCount == 0 && len(inserted) == 0 {
		a.mu.Unlock()
		return nil
	}
	removed := append([]llm.Message(nil), cur[start:start+deleteCount]...)
	next := make([]llm.Message, 0, len(cur)-deleteCount+len(inserted))
	next = append(next, cur[:start]...)
	next = append(next, inserted...)
	next = append(next, cur[start+deleteCount:]...)
	*list = next
	a.mu.Unlock()

	sp := InboxSplice{Target: target, Start: start, RemovedCount: deleteCount, Inserted: append([]llm.Message{}, inserted...)}
	if canceled && deleteCount > 0 {
		sp.Outcome = "canceled"
	}
	a.spliceQueueMu.Lock()
	a.spliceQueue = append(a.spliceQueue, sp)
	a.spliceQueueMu.Unlock()
	return removed
}

// flushSplices drains queued splice records into the session log in order.
// A call that finds another drain in progress returns at once: the active
// drainer appends its records (reentrant listeners never block).
func (a *ReactLoopAgent) flushSplices() {
	a.spliceQueueMu.Lock()
	if a.spliceFlushing {
		a.spliceQueueMu.Unlock()
		return
	}
	a.spliceFlushing = true
	for len(a.spliceQueue) > 0 {
		sp := a.spliceQueue[0]
		a.spliceQueue = a.spliceQueue[1:]
		a.spliceQueueMu.Unlock()
		a.sess.Append(InboxSplicedEvent, sp)
		a.spliceQueueMu.Lock()
	}
	a.spliceFlushing = false
	a.spliceQueueMu.Unlock()
}

// splice is spliceLocked + flush for single-step mutations.
func (a *ReactLoopAgent) splice(target string, start, deleteCount int, inserted []llm.Message, canceled bool) []llm.Message {
	a.spliceMu.Lock()
	removed := a.spliceLocked(target, start, deleteCount, inserted, canceled)
	a.spliceMu.Unlock()
	a.flushSplices()
	return removed
}

// locateLocked finds a pending message; the caller holds spliceMu.
func (a *ReactLoopAgent) locateLocked(id string) (target string, index int, msg llm.Message, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, m := range a.inbox {
		if m.ID == id {
			return InboxNextTurn, i, m, true
		}
	}
	for i, m := range a.nextStep {
		if m.ID == id {
			return InboxNextStep, i, m, true
		}
	}
	return "", 0, llm.Message{}, false
}

// claimBatch removes the batch one step consumes (dsh ReactLoopInbox.claim):
// every steered message, then — at a turn boundary — one queued turn.
func (a *ReactLoopAgent) claimBatch(nextTurn bool) []llm.Message {
	a.spliceMu.Lock()
	claimed := a.spliceLocked(InboxNextStep, 0, len(a.nextStepSnapshot()), nil, false)
	if nextTurn {
		claimed = append(claimed, a.spliceLocked(InboxNextTurn, 0, 1, nil, false)...)
	}
	a.spliceMu.Unlock()
	a.flushSplices()
	return claimed
}

// clearInbox durably cancels all pending input, next-step before next-turn
// (dsh ReactLoopInbox.clear). Returns the discarded messages.
func (a *ReactLoopAgent) clearInbox() []llm.Message {
	a.spliceMu.Lock()
	removed := a.spliceLocked(InboxNextStep, 0, len(a.nextStepSnapshot()), nil, true)
	a.mu.Lock()
	n := len(a.inbox)
	a.mu.Unlock()
	removed = append(removed, a.spliceLocked(InboxNextTurn, 0, n, nil, true)...)
	a.spliceMu.Unlock()
	a.flushSplices()
	return removed
}

func (a *ReactLoopAgent) nextStepSnapshot() []llm.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nextStep
}

// A retry is a single durable next-turn insertion. Fold the move by ID
// so a restart cannot observe a separate deletion without its insertion.
func withoutRetried(held, inserted []llm.Message) []llm.Message {
	if len(held) == 0 || len(inserted) == 0 {
		return held
	}
	return slices.DeleteFunc(slices.Clone(held), func(m llm.Message) bool {
		return slices.ContainsFunc(inserted, func(n llm.Message) bool { return n.ID == m.ID })
	})
}

// ResolveHeld consumes a held occurrence at most once. An explicit retry
// binds the target shown on the confirmation button, never a later default.
func (a *ReactLoopAgent) ResolveHeld(id, provider, model string, retry bool) (string, bool) {
	a.spliceMu.Lock()
	a.mu.Lock()
	idx := slices.IndexFunc(a.held, func(m llm.Message) bool { return m.ID == id })
	if idx < 0 {
		a.mu.Unlock()
		a.spliceMu.Unlock()
		return "", false
	}
	m := a.held[idx]
	a.mu.Unlock()
	if retry {
		m.Source.Metadata = map[string]any{"expectedProvider": provider, "expectedModel": model}
		a.spliceLocked(InboxNextTurn, -1, 0, []llm.Message{m}, false)
	} else {
		a.spliceLocked(InboxHeld, idx, 1, nil, true)
	}
	a.spliceMu.Unlock()
	a.flushSplices()
	if retry {
		a.emitInboxInserted(m)
		_ = a.wakeFor(a.wakingAfterAbort())
	} else {
		a.emitInboxRemoved(m)
	}
	return m.Source.RpcID, true
}

// Guard against a repeated RPC, including after reactivation. Explicit
// confirmation reuses the original occurrence instead of calling Send.
func (a *ReactLoopAgent) admitPrompt(m llm.Message) error {
	id := m.Source.RpcID
	if id == "" || expectedRoute(m).Provider == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admitted[id] {
		return fmt.Errorf("该消息已受理，请检查队列或会话记录")
	}
	if a.admitted == nil {
		a.admitted = make(map[string]bool)
	}
	a.admitted[id] = true
	return nil
}

// ResumePending requires an explicit action on a still-pending occurrence.
// Never latch a wake while Stop is draining an in-flight step.
func (a *ReactLoopAgent) ResumePending(id string) bool {
	a.spliceMu.Lock()
	_, _, _, found := a.locateLocked(id)
	a.spliceMu.Unlock()
	return found && a.Status() == "idle" && a.wake() == nil
}
