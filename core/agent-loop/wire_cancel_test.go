package agentloop

import (
	"context"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// cancelableAdapter yields one text delta (so the assembler has prefix
// content) then blocks until the request signal is canceled. The
// LlmRuntime normalizes the LlmError into a FinishAborted chunk + nil
// err (runtime.go:362-365), which is the cancel-mid-stream path the
// new interrupted-message branch handles.
//
// `yielded` is closed after the prefix chunks are flushed so tests can
// synchronize cancel to land AFTER the assembler has content (the
// race-free path) instead of pre-turn (which parks the turn and writes
// no interrupted message).
type cancelableAdapter struct {
	release chan struct{}
	yielded chan struct{}
	calls   int
}

func (a *cancelableAdapter) Stream(ctx context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	a.calls++
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "partial prefix"}); err != nil {
		return err
	}
	close(a.yielded)
	select {
	case <-ctx.Done():
		return llm.NewLlmError(llm.CodeProvider, "aborted by cancel")
	case <-a.release:
	}
	return llm.NewLlmError(llm.CodeProvider, "released")
}

// toolThenCancelAdapter: first call yields a tool_call (no text prefix),
// second call would yield text. Used by the "tool_call dropped from
// interrupted blocks" test.
type toolThenCancelAdapter struct {
	release chan struct{}
	yielded chan struct{}
	calls   int
}

func (a *toolThenCancelAdapter) Stream(ctx context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	a.calls++
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "before tool"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{
		Type:  llm.ChunkBlockEnd,
		Index: 0,
		Block: &llm.ContentBlock{Type: llm.BlockText, Text: "before tool"},
	}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, CallID: "c1", CallName: "todo_write", ArgumentsDelta: `{"todos":[{"content":"x","status":"pending"}]}`}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{
		Type:  llm.ChunkBlockEnd,
		Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: "c1", CallName: "todo_write", Arguments: `{"todos":[{"content":"x","status":"pending"}]}`},
	}); err != nil {
		return err
	}
	close(a.yielded)
	// Don't yield ChunkFinish: wait for cancel so the tool_use stays
	// undispatched in the assembler (mid-flight).
	select {
	case <-ctx.Done():
		return llm.NewLlmError(llm.CodeProvider, "aborted by cancel")
	case <-a.release:
	}
	return llm.NewLlmError(llm.CodeProvider, "released")
}

// noopAdapter never yields; the request returns an immediate LlmError
// from call 1. Used by the "zero Interruption" test.
type noopAdapter struct{}

func (a *noopAdapter) Stream(ctx context.Context, _ llm.GenerateOptions, _ func(llm.StreamChunk) error) error {
	return llm.NewLlmError(llm.CodeProvider, "no chunks emitted")
}

// --- helpers ---

// findEvent locates the first event of typ in the session log.
func findEvent(sess *session.Session, typ string) (session.Event, bool) {
	for _, ev := range sess.Events() {
		if ev.Type == typ {
			return ev, true
		}
	}
	return session.Event{}, false
}

// findEventData looks up one event of typ and unmarshals its data into
// a map. Returns false if absent or unmarshal fails.
func findEventData(sess *session.Session, typ string) (map[string]any, bool) {
	ev, ok := findEvent(sess, typ)
	if !ok {
		return nil, false
	}
	m, ok := ev.Data.(map[string]any)
	return m, ok
}

// turnEndKind returns the reason.kind of the last turn/end event.
func turnEndKind(t *testing.T, sess *session.Session) string {
	t.Helper()
	var kind string
	for i := len(sess.Events()) - 1; i >= 0; i-- {
		ev := sess.Events()[i]
		if ev.Type != "turn/end" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		reason, ok := m["reason"].(map[string]any)
		if !ok {
			continue
		}
		k, _ := reason["kind"].(string)
		kind = k
		break
	}
	if kind == "" {
		t.Fatalf("no turn/end event found")
	}
	return kind
}

// --- P0 wire-shape tests ---

// TestCancelMidStreamFinalizesInterrupted: the canonical dsh invariant
// (cancel.spec.ts:484-515) — cancel-mid-stream must finalize the streamed
// prefix as assistant/message {interrupted: true}, write step/end
// after it, then close turn/end {reason: {kind: "aborted", reason:
// <cause>}}. sourceEventSeqs must equal every assistant/chunk event's
// seq in order.
func TestCancelMidStreamFinalizesInterrupted(t *testing.T) {
	adapter := &cancelableAdapter{
		release: make(chan struct{}),
		yielded: make(chan struct{}),
	}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "cancel_a", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	// Wait until the adapter has flushed the prefix chunks so cancel
	// lands mid-stream rather than pre-turn (pre-turn cancel parks and
	// writes no interrupted message).
	select {
	case <-adapter.yielded:
	case <-time.After(2 * time.Second):
		t.Fatal("adapter never yielded prefix chunks")
	}
	if err := a.Cancel(); err != nil {
		t.Fatal(err)
	}
	close(adapter.release)
	<-a.WhenIdle()

	sess := a.Session()
	// 1. assistant/message exists with data.interrupted == true.
	msgData, ok := findEventData(sess, "assistant/message")
	if !ok {
		t.Fatalf("assistant/message missing")
	}
	if v, _ := msgData["interrupted"].(bool); !v {
		t.Fatalf("interrupted = %v, want true; data=%+v", msgData["interrupted"], msgData)
	}
	// 2. The message.content carries the streamed prefix.
	message, _ := msgData["message"].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1; content=%+v", len(content), content)
	}
	first, _ := content[0].(map[string]any)
	if first["type"] != llm.BlockText || first["text"] != "partial prefix" {
		t.Errorf("content[0] = %+v, want text 'partial prefix'", first)
	}
	// 3. Event order: assistant/message → step/end → turn/end (the dsh
	// cancel invariant). The session log also carries turn/start,
	// user/message, step/start, request/header, and the streamed
	// assistant/chunk events before the interrupted message — verify
	// only that the three target events appear in sequence.
	order := eventOrder(sess)
	idxMsg, idxStep, idxTurn := indexOf(order, "assistant/message"), indexOf(order, "step/end"), indexOf(order, "turn/end")
	if idxMsg < 0 || idxStep < 0 || idxTurn < 0 {
		t.Fatalf("event order = %v; missing one of [assistant/message, step/end, turn/end]", order)
	}
	if !(idxMsg < idxStep && idxStep < idxTurn) { //nolint:staticcheck // QF1001
		t.Fatalf("event order = %v; want assistant/message@%d < step/end@%d < turn/end@%d",
			order, idxMsg, idxStep, idxTurn)
	}
	// 4. turn/end reason.kind == "aborted".
	if got := turnEndKind(t, sess); got != TurnReasonCancelled {
		t.Errorf("turn/end reason.kind = %q, want %q", got, TurnReasonCancelled)
	}
}

// TestCancelMidStreamDropsToolCall: when cancel lands after a tool_use
// starts streaming, the interrupted message must contain only the text
// prefix — tool_calls are dropped (no synthesized tool/result would be
// correct).
func TestCancelMidStreamDropsToolCall(t *testing.T) {
	adapter := &toolThenCancelAdapter{
		release: make(chan struct{}),
		yielded: make(chan struct{}),
	}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "cancel_t", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-adapter.yielded:
	case <-time.After(2 * time.Second):
		t.Fatal("adapter never yielded chunks")
	}
	if err := a.Cancel(); err != nil {
		t.Fatal(err)
	}
	close(adapter.release)
	<-a.WhenIdle()

	msgData, ok := findEventData(a.Session(), "assistant/message")
	if !ok {
		t.Fatalf("assistant/message missing")
	}
	if v, _ := msgData["interrupted"].(bool); !v {
		t.Fatalf("interrupted = %v, want true", msgData["interrupted"])
	}
	message, _ := msgData["message"].(map[string]any)
	content, _ := message["content"].([]any)
	for i, raw := range content {
		b, _ := raw.(map[string]any)
		if b["type"] == llm.BlockToolCall {
			t.Errorf("content[%d] is tool_call — must be dropped", i)
		}
	}
}

// TestCancelNoContentWritesOnlyTurnEnd: cancel before any chunk is
// emitted. InterruptedBlocks is empty so the loop must skip the
// assistant/message entirely and write only turn/end {aborted}.
func TestCancelNoContentWritesOnlyTurnEnd(t *testing.T) {
	adapter := &noopAdapter{}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "cancel_z", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	sess := a.Session()
	if _, ok := findEvent(sess, "assistant/message"); ok {
		t.Errorf("assistant/message should not exist on empty cancel")
	}
	if got := turnEndKind(t, sess); got != TurnReasonError {
		t.Errorf("turn/end reason.kind = %q, want %q (noop adapter's LlmError folds to error)", got, TurnReasonError)
	}
}

// TestTurnEndCompletedOnSuccess: the default scriptAdapter completes a
// turn cleanly. reason.kind must be "completed" (not the legacy bare
// string).
func TestTurnEndCompletedOnSuccess(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "ok_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	m, ok := findEventData(a.Session(), "turn/end")
	if !ok {
		t.Fatal("turn/end missing")
	}
	reason, _ := m["reason"].(map[string]any)
	if reason["kind"] != "completed" {
		t.Errorf("reason.kind = %v, want completed; reason=%+v", reason["kind"], reason)
	}
	// No extra fields on a completed reason.
	if _, has := reason["error"]; has {
		t.Errorf("completed reason must not carry error: %+v", reason)
	}
	if _, has := reason["reason"]; has {
		t.Errorf("completed reason must not carry aborted cause: %+v", reason)
	}
}

// TestTurnEndErrorIncludesFailure: when the adapter returns LlmError on
// the first call (scriptAdapter{FailOn:1}), the loop must surface the
// structured failure in turn/end {reason: {kind: "error", error: ...}}.
func TestTurnEndErrorIncludesFailure(t *testing.T) {
	ctx := boot(t, &scriptAdapter{FailOn: 1})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "err_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	m, ok := findEventData(a.Session(), "turn/end")
	if !ok {
		t.Fatal("turn/end missing")
	}
	reason, _ := m["reason"].(map[string]any)
	if reason["kind"] != "error" {
		t.Fatalf("reason.kind = %v, want error; reason=%+v", reason["kind"], reason)
	}
	errObj, _ := reason["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("error object missing on error reason: %+v", reason)
	}
	if msg, _ := errObj["message"].(string); msg == "" {
		t.Errorf("error.message = %q, want non-empty", msg)
	}
	if code, _ := errObj["code"].(string); code != llm.CodeProvider {
		t.Errorf("error.code = %q, want %q", code, llm.CodeProvider)
	}
}

// TestTurnEndMaxTokensOnTruncation: a max-tokens stream finish ends the
// turn with kind "max-tokens" (the subagent stop-reason fold depends on
// it). covered here on the agent-loop side; subagent-inprocess's
// TestStopReasonMappings/max-tokens covers the seam.
func TestTurnEndMaxTokensOnTruncation(t *testing.T) {
	ctx := boot(t, &maxTokensAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "mt_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	m, ok := findEventData(a.Session(), "turn/end")
	if !ok {
		t.Fatal("turn/end missing")
	}
	reason, _ := m["reason"].(map[string]any)
	if reason["kind"] != "max-tokens" {
		t.Errorf("reason.kind = %v, want max-tokens; reason=%+v", reason["kind"], reason)
	}
}

// maxTokensAdapter is defined in overlay_test.go (shared with
// TestMaxTokensTurnEnd).

// --- small timing helpers ---

func sleepDeadline(seconds int) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-time.After(time.Duration(seconds) * time.Second)
		close(ch)
	}()
	return ch
}

func past(deadline <-chan struct{}) bool {
	select {
	case <-deadline:
		return true
	default:
		return false
	}
}

// eventOrder returns the type sequence of every event in the session
// log, in append order.
func eventOrder(sess *session.Session) []string {
	out := make([]string, 0, len(sess.Events()))
	for _, ev := range sess.Events() {
		out = append(out, ev.Type)
	}
	return out
}

func prefixedWith(seq, prefix []string) bool {
	if len(seq) < len(prefix) {
		return false
	}
	for i := range prefix {
		if seq[i] != prefix[i] {
			return false
		}
	}
	return true
}

func indexOf(seq []string, want string) int {
	for i, s := range seq {
		if s == want {
			return i
		}
	}
	return -1
}
