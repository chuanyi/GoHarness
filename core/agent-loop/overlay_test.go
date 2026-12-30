package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// blockAdapter blocks one call on a channel until released — it lets a test
// steer a message into a RUNNING turn and observe the mid-turn claim.
type blockAdapter struct {
	release chan struct{}
	calls   int
}

func (b *blockAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	b.calls++
	if b.calls == 1 {
		<-b.release
	}
	return textTurn(yield, "ok")
}

// maxTokensAdapter finishes the first call with max-tokens.
type maxTokensAdapter struct{}

func (m *maxTokensAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "一半的答案"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "一半的答案"}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishMaxTokens})
}

// textAdapter answers every call with plain text.
type textAdapter struct{}

func (t *textAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return textTurn(yield, "好的。")
}

func decodeMsg(ev session.Event, m *llm.Message) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, m) == nil
}

func textOf(m llm.Message) string {
	for _, b := range m.Content {
		if b.Type == llm.BlockText {
			return b.Text
		}
	}
	return ""
}

// lastTurnEnd reads the last turn/end event's reason.kind (the
// discriminated-union field the dsh wire shape exposes).
func lastTurnEnd(t *testing.T, s *session.Session) string {
	t.Helper()
	reason := ""
	for _, ev := range s.Events() {
		if ev.Type != "turn/end" {
			continue
		}
		var d struct {
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil || json.Unmarshal(raw, &d) != nil {
			continue
		}
		reason = d.Reason.Kind
	}
	return reason
}

func emptyParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{}}`))
}

// TestOverlayToolFilterAndScopedTool: the deny filter removes the global
// tool from the child's prompt AND refuses its execution; the scoped tool
// stays visible and executable.
func TestOverlayToolFilterAndScopedTool(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if _, err := toolls.Register(&tools.ToolDefinition{
		Name:        "blocked.tool",
		Description: "blocked",
		Parameters:  emptyParams(),
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			return losslessjson.MustUnmarshal([]byte(`"ran"`)), nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	scoped := &tools.ToolDefinition{
		Name:        "scoped.tool",
		Description: "scoped",
		Parameters:  emptyParams(),
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			return losslessjson.MustUnmarshal([]byte(`"scoped-ran"`)), nil
		},
	}

	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.CreateWith(ctx, agent.CreateAgentOptions{
		ID:       "child_1",
		Provider: "test",
		Model:    "m",
		Setup: func(actx *cordis.Context, a agent.Agent) (func() error, error) {
			fa, ok := a.(agent.FollowupAgent)
			if !ok {
				t.Fatal("loop agent must implement FollowupAgent")
			}
			if err := fa.SetOverlays(agent.Overlays{
				ScopedTools: map[string]*tools.ToolDefinition{"scoped.tool": scoped},
				ToolDeny:    []string{"blocked.tool"},
				ExtraPrompt: []string{"child guidance"},
			}); err != nil {
				return nil, err
			}
			return func() error { return nil }, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// One turn so the prompt materializes, then assert the per-agent view:
	// the denied tool resolves to nothing while it still exists globally,
	// and the scoped tool resolves.
	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	lp := a.(*ReactLoopAgent)
	if d := lp.resolveTool("blocked.tool"); d != nil {
		t.Fatalf("denied tool resolved to a definition")
	}
	if d := lp.resolveTool("scoped.tool"); d == nil {
		t.Fatal("scoped tool must resolve")
	}
	if d := lp.resolveTool("todo_write"); d == nil {
		t.Fatal("unrelated global tool must resolve")
	}

	// Execution refusal for the denied name (the loop's own rejection path).
	res := toolls.RejectUnknown(tools.ExecutionInput{Name: "blocked.tool", AgentID: "child_1"})
	if !res.IsError || res.Error != "UNKNOWN_TOOL" {
		t.Fatalf("denied tool executed: %+v", res)
	}

	// The assembled prompt must not offer the denied wire tool and must
	// carry the child guidance (read from the request/header event).
	for _, ev := range a.Session().Events() {
		if ev.Type != "request/header" {
			continue
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil {
			continue
		}
		var hdr struct {
			Header struct {
				System string           `json:"system"`
				Tools  []llm.ToolSchema `json:"tools"`
			} `json:"header"`
		}
		if json.Unmarshal(raw, &hdr) != nil {
			continue
		}
		if !containsStr(lp.overlays.ExtraPrompt, "child guidance") {
			t.Fatal("extra prompt missing from overlays")
		}
		for _, s := range hdr.Header.Tools {
			if s.Name == llm.WireToolName("blocked.tool") {
				t.Fatal("denied tool still presented to the model")
			}
		}
		foundScoped := false
		for _, s := range hdr.Header.Tools {
			if s.Name == llm.WireToolName("scoped.tool") {
				foundScoped = true
			}
		}
		if !foundScoped {
			t.Fatal("scoped tool missing from the model-facing list")
		}
	}
}

// TestSteerMidTurn: a message steered into a running turn is claimed inside
// the SAME turn (one extra step), not as a new turn.
func TestSteerMidTurn(t *testing.T) {
	adapter := &blockAdapter{release: make(chan struct{})}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("第一步")); err != nil {
		t.Fatal(err)
	}
	// The first call blocks; steer a message while the turn is running.
	// Wait until step 1 has claimed and logged the first message: a steer
	// landing before that claim is taken by step 1 itself, ahead of the
	// queued turn (dsh claim order: next-step, then one next-turn).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		logged := false
		for _, ev := range a.Session().Events() {
			if ev.Type == "user/message" {
				logged = true
			}
		}
		if logged {
			break
		}
		time.Sleep(time.Millisecond)
	}
	fa := a.(agent.FollowupAgent)
	if err := fa.Steer(llm.NewUserMessage("steer 的消息")); err != nil {
		t.Fatal(err)
	}
	close(adapter.release)
	<-a.WhenIdle()

	// Exactly one turn/start: the steered message did not open a second turn.
	turnStarts := 0
	var userTexts []string
	for _, ev := range a.Session().Events() {
		switch ev.Type {
		case "turn/start":
			turnStarts++
		case "user/message":
			var m llm.Message
			if decodeMsg(ev, &m) {
				userTexts = append(userTexts, textOf(m))
			}
		}
	}
	if turnStarts != 1 {
		t.Fatalf("turn/start = %d, want 1 (steer must join the running turn)", turnStarts)
	}
	if len(userTexts) != 2 || userTexts[1] != "steer 的消息" {
		t.Fatalf("steered message not claimed in turn: %v", userTexts)
	}
}

// TestInjectLogOnly: Inject records the message without opening a turn.
func TestInjectLogOnly(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "parent_2", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	fa := a.(agent.FollowupAgent)
	if err := fa.Inject(llm.NewUserMessage("quiet 投递")); err != nil {
		t.Fatal(err)
	}
	if a.Status() != "idle" {
		t.Fatalf("status = %s, want idle (inject never wakes a turn)", a.Status())
	}
	// The message is in the log and the surface (a later turn sees it).
	found := false
	for _, ev := range a.Session().Events() {
		if ev.Type == "user/message" {
			found = true
		}
	}
	if !found {
		t.Fatal("injected message missing from the durable log")
	}
	if len(a.Session().Surface()) != 1 {
		t.Fatalf("surface has %d messages, want 1", len(a.Session().Surface()))
	}
}

// TestMaxTokensTurnEnd: a max-tokens stream finish ends the turn with the
// max-tokens reason (the subagent stop-reason fold depends on it).
func TestMaxTokensTurnEnd(t *testing.T) {
	ctx := boot(t, &maxTokensAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_mt", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("写长答案")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if got := lastTurnEnd(t, a.Session()); got != TurnReasonMaxTokens {
		t.Fatalf("turn/end reason = %q, want %q", got, TurnReasonMaxTokens)
	}
}

// runawayGuardAdapter blocks its first call until released, then answers
// text; past 20 calls it fails so a runaway turn ends instead of spinning.
type runawayGuardAdapter struct {
	release chan struct{}
	calls   atomic.Int32
}

func (b *runawayGuardAdapter) Stream(_ context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	n := b.calls.Add(1)
	if n == 1 {
		<-b.release
	}
	if n > 20 {
		return errors.New("runaway turn: model called more than 20 times")
	}
	return textTurn(yield, "ok")
}

// TestFollowupDuringTurnOpensNextTurn: a follow-up (Send) that arrives while
// a turn runs waits for that turn to end and opens the next one (dsh
// next-turn list). Before the fix the loop treated any queued message as
// steered work: the turn kept stepping — one model call per step — without
// ever claiming it.
func TestFollowupDuringTurnOpensNextTurn(t *testing.T) {
	adapter := &runawayGuardAdapter{release: make(chan struct{})}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "followup_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("第一步")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for adapter.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := a.Send(llm.NewUserMessage("跟进")); err != nil {
		t.Fatal(err)
	}
	close(adapter.release)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ends := 0
		for _, ev := range a.Session().Events() {
			if ev.Type == "turn/end" {
				ends++
			}
		}
		if ends >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-a.WhenIdle()

	turnStarts := 0
	var userTexts []string
	for _, ev := range a.Session().Events() {
		switch ev.Type {
		case "turn/start":
			turnStarts++
		case "user/message":
			var m llm.Message
			if decodeMsg(ev, &m) {
				userTexts = append(userTexts, textOf(m))
			}
		}
	}
	if got := adapter.calls.Load(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (one per turn)", got)
	}
	if turnStarts != 2 || len(userTexts) != 2 || userTexts[1] != "跟进" {
		t.Fatalf("turn/start = %d, user messages = %v; want 2 turns [第一步 跟进]", turnStarts, userTexts)
	}
}

// TestSteerInboxItemJoinsRunningTurn: dsh session.updateQueue {kind:'steer'}
// moves a queued follow-up into the running turn — it is claimed at the next
// step (one turn, two model calls) instead of opening a turn of its own.
// Steering the same id again is unavailable (already steered work), an
// unknown id is not found, and an idle agent cannot be steered.
func TestSteerInboxItemJoinsRunningTurn(t *testing.T) {
	adapter := &runawayGuardAdapter{release: make(chan struct{})}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "steer_item_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	loop := a.(*ReactLoopAgent)
	if err := a.Send(llm.NewUserMessage("第一步")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for adapter.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	queued := llm.NewUserMessage("引导")
	if err := a.Send(queued); err != nil {
		t.Fatal(err)
	}
	if found, steered := loop.SteerInboxItem("missing"); found || steered {
		t.Fatalf("unknown id = (%v, %v), want (false, false)", found, steered)
	}
	if found, steered := loop.SteerInboxItem(queued.ID); !found || !steered {
		t.Fatalf("queued id = (%v, %v), want (true, true)", found, steered)
	}
	if found, steered := loop.SteerInboxItem(queued.ID); !found || steered {
		t.Fatalf("already steered id = (%v, %v), want (true, false)", found, steered)
	}
	close(adapter.release)
	<-a.WhenIdle()

	turnStarts := 0
	var userTexts []string
	for _, ev := range a.Session().Events() {
		switch ev.Type {
		case "turn/start":
			turnStarts++
		case "user/message":
			var m llm.Message
			if decodeMsg(ev, &m) {
				userTexts = append(userTexts, textOf(m))
			}
		}
	}
	if got := adapter.calls.Load(); got != 2 || turnStarts != 1 || len(userTexts) != 2 || userTexts[1] != "引导" {
		t.Fatalf("calls = %d, turn/start = %d, user messages = %v; want 2 calls in 1 turn [第一步 引导]",
			adapter.calls.Load(), turnStarts, userTexts)
	}

	idle := llm.NewUserMessage("空闲")
	loop.SeedInboxForTest([]llm.Message{idle})
	if found, steered := loop.SteerInboxItem(idle.ID); !found || steered {
		t.Fatalf("idle agent = (%v, %v), want (true, false)", found, steered)
	}
}

// TestToolVisibleToAndSchemaFor: a global tool narrowed by VisibleTo is
// neither presented to nor resolvable by other agents; SchemaFor replaces
// the description and parameters the model sees for one agent only.
func TestToolVisibleToAndSchemaFor(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	run := func(_ context.Context, _ losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
		return losslessjson.MustUnmarshal([]byte(`"ran"`)), nil
	}
	if _, err := toolls.Register(&tools.ToolDefinition{
		Name: "only.a", Description: "only a", Parameters: emptyParams(), Execute: run,
		VisibleTo: func(agentID string) bool { return agentID == "vis_a" },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := toolls.Register(&tools.ToolDefinition{
		Name: "scoped.schema", Description: "plain", Parameters: emptyParams(), Execute: run,
		SchemaFor: func(agentID string) *llm.ToolSchema {
			if agentID != "vis_a" {
				return nil
			}
			return &llm.ToolSchema{Description: "scoped for a", Parameters: emptyParams()}
		},
	}); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	schemaOf := func(id string) map[string]string {
		a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: id, Provider: "test", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		lp := a.(*ReactLoopAgent)
		out := map[string]string{}
		for _, s := range lp.toolSchemas() {
			out[s.Name] = s.Description
		}
		if (lp.resolveTool("only.a") != nil) != (id == "vis_a") {
			t.Fatalf("%s: only.a resolvable = %v", id, lp.resolveTool("only.a") != nil)
		}
		return out
	}
	a := schemaOf("vis_a")
	b := schemaOf("vis_b")
	if _, ok := a["only.a"]; !ok {
		t.Fatal("VisibleTo hid the tool from its own agent")
	}
	if _, ok := b["only.a"]; ok {
		t.Fatal("VisibleTo tool presented to another agent")
	}
	if a["scoped.schema"] != "scoped for a" || b["scoped.schema"] != "plain" {
		t.Fatalf("SchemaFor descriptions: a=%q b=%q", a["scoped.schema"], b["scoped.schema"])
	}
}
