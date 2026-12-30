package client

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ItemKind classifies one transcript row.
type ItemKind int

const (
	ItemUser ItemKind = iota
	ItemAssistant
	ItemThinking
	ItemTool
	ItemNotice
	ItemError
	ItemCommand // a slash command (Text) and its result (Detail)
	ItemChanges
	ItemDeliverables
)

// ToolStatus is a tool call's lifecycle.
type ToolStatus int

const (
	ToolPending ToolStatus = iota // arguments still streaming
	ToolRunning
	ToolDone
	ToolFailed
)

// ToolCall is the tool half of an ItemTool row.
type ToolCall struct {
	CallID string
	Name   string
	Args   string
	Status ToolStatus
	Output string
	Value  json.RawMessage
}

// Item is one render-ready transcript row.
type PresentedFile struct {
	Path        string `json:"path"`
	Description string `json:"description"`
}

type Item struct {
	Compaction   bool // keep this notice visible after the turn folds
	Files        []PresentedFile
	ChangeSeq    int64
	ChangeCount  *int
	ChangeFailed bool
	Attachments  []string
	Key          string
	Kind         ItemKind
	Text         string
	Streaming    bool
	Turn         int
	Step         int
	Tool         *ToolCall
	// Detail / Failed carry a command row's result.
	Detail string
	Failed bool
	// ForkAt is the session.fork cut that rewinds to just before this
	// user row's turn (the previous turn/end); -1 when there is none.
	ForkAt int64
	// Started / ThinkMs time a reasoning block (epoch ms of its
	// block-start chunk; block-start → block-end duration, 0 = unknown).
	Started int64
	ThinkMs int64
}

// TurnTiming describes the recorded boundaries used by the desktop transcript.
type TurnTiming struct {
	StartSeq  int64
	Started   int64
	Ended     int64
	Completed bool
}

// Conversation folds one session's follow frames into transcript rows.
// It is not goroutine-safe: one owner applies frames and reads state.
type Conversation struct {
	IncludeArtifacts  bool
	ID                string
	Header            SessionHeader
	Items             []*Item
	Running           bool
	TurnOutcome       string
	execution         executionState
	TurnStarted       int64 // epoch ms of the open turn's turn/start
	TurnTimings       map[int]TurnTiming
	ChildEvents       []ChildEvent
	Title             string
	Todos             []Todo
	Usage             TokenUsage // last request's usage
	Cursor            int64      // last applied seq
	FirstSeq          int64      // earliest record in the follow snapshot
	ChangeSeq         int64      // most recent workspace/changes record
	ChangeTurn        int
	ChangeFailureTurn int // latest unresolved capture failure
	HasMore           bool
	Projections       map[string]json.RawMessage

	// Typed projection cuts the view reads every frame.
	Model         ModelRef
	Context       ContextPressure
	ContextRoute  ModelRef // last request/context in the followed history
	ContextInput  int      // settled input, invalidated by a surface replacement
	Compacting    bool
	Permission    PermissionSelect
	Plan          PlanState
	Held          []Message
	controlSeq    map[string]int64
	QueueHead     string
	Queued        []string // prompts waiting in the agent inbox
	ModelOverride ModelRef
	Goal          GoalState
	Children      []ChildRef
	// TurnEnded is the epoch ms of the last turn/end (subagent rows show
	// durations).
	TurnEnded int64

	lastTurnEnd int64 // seq of the last turn/end (-1: none)

	commands map[string]*Item
	localSeq int

	tools    map[toolPosition]*Item
	live     map[int]*Item // in-flight step blocks by chunk index
	liveTurn int
	liveStep int
	revision uint64
}

// NewConversation returns an empty conversation for one session.
func NewConversation(id string) *Conversation {
	return &Conversation{ID: id, Cursor: -1, lastTurnEnd: -1, tools: map[toolPosition]*Item{}, live: map[int]*Item{}, commands: map[string]*Item{}, Projections: map[string]json.RawMessage{}}
}

// Stats summarizes the conversation for a parent's subagent row.
func (c *Conversation) Stats() (toolUses int, lastTool *ToolCall, lastText string) {
	for _, it := range c.Items {
		switch it.Kind {
		case ItemTool:
			toolUses++
			lastTool = it.Tool
		case ItemAssistant:
			lastText = it.Text
		}
	}
	return toolUses, lastTool, lastText
}

type toolPosition struct {
	turn, step int
	callID     string
}

// ToolByCall finds the latest row for an interactive approval.
func (c *Conversation) ToolByCall(callID string) *Item {
	for i := len(c.Items) - 1; i >= 0; i-- {
		if it := c.Items[i]; it.Tool != nil && it.Tool.CallID == callID {
			return it
		}
	}
	return nil
}

func (c *Conversation) toolAt(pos toolPosition) *Item {
	if it := c.tools[pos]; it != nil {
		return it
	}
	if pos.turn == 0 && pos.step == 0 {
		it := c.ToolByCall(pos.callID)
		if it != nil && !it.Streaming {
			return it
		}
	}
	return nil
}

// Revision increments on every change (cheap dirty check for views).
func (c *Conversation) Revision() uint64 { return c.revision }

// ApplyFrame folds one session/follow frame.
func (c *Conversation) ApplyFrame(f FollowFrame) {
	switch f.Type {
	case "snapshot":
		// Preserve live values newer than this snapshot. Older control frames
		// from the independent reader must not undo a reset or queue change.
		seqs, values := c.controlSeq, c.Projections
		catalog := c.Projections["subagentCatalog"]
		c.reset()
		if catalog != nil {
			c.ApplyProjection("subagentCatalog", catalog)
		}
		if f.Header != nil {
			c.Header = *f.Header
		}
		c.HasMore = f.HasMore
		if len(f.Records) != 0 {
			c.FirstSeq = f.Records[0].Event.Seq
		}
		if f.Projections != nil {
			c.applyProjections(f.Projections.Values)
			// A short history page may omit an unchanged request/context.
			var selection struct{ LastUsed ModelRef }
			if json.Unmarshal(c.Projections["modelSelection"], &selection) == nil {
				c.ContextRoute = selection.LastUsed
			}
		}
		c.controlSeq = make(map[string]int64)
		for _, key := range []string{"modelSelection", "inbox"} {
			cut := f.Cursor
			if f.Projections != nil {
				cut = f.Projections.AsOfSeq
			}
			if seq, ok := seqs[key]; ok && seq > cut {
				c.ApplyProjection(key, values[key])
				cut = seq
			}
			c.controlSeq[key] = cut
		}
		for _, r := range f.Records {
			c.Apply(r.Event)
		}
		if f.Cursor > c.Cursor {
			c.Cursor = f.Cursor
		}
	case "event":
		if f.Event != nil && (f.SessionID == "" || f.SessionID == c.ID) {
			c.Apply(*f.Event)
		}
	}
	c.revision++
}

func (c *Conversation) reset() {
	id, artifacts := c.ID, c.IncludeArtifacts
	*c = *NewConversation(id)
	c.IncludeArtifacts = artifacts
}

func (c *Conversation) applyProjections(values map[string]json.RawMessage) {
	for k, v := range values {
		c.ApplyProjection(k, v)
	}
}

// ApplyProjection folds one projection value (snapshot cut or a live
// session/control frame).
func (c *Conversation) ApplyProjection(key string, raw json.RawMessage) {
	// Direct-child discovery is append-only within this conversation.
	// Ignore a delayed prefix, including one from a prior control frame.
	if key == "subagentCatalog" {
		var refs []ChildRef
		if json.Unmarshal(raw, &refs) != nil || (len(refs) < len(c.Children) && slices.Equal(refs, c.Children[:len(refs)])) {
			return
		}
		c.Children = refs
	}
	c.Projections[key] = raw
	c.revision++
	switch key {
	case "title":
		if t := decodeTitle(raw); t != "" {
			c.Title = t
		}
	case "todos":
		var todos []Todo
		if json.Unmarshal(raw, &todos) == nil {
			c.Todos = todos
		}
	case "modelSelection":
		var sel struct {
			LastUsed *ModelRef `json:"lastUsed"`
			Next     *ModelRef `json:"next"`
			Override *ModelRef `json:"override"`
		}
		if json.Unmarshal(raw, &sel) == nil {
			c.ModelOverride = ModelRef{}
			switch {
			case sel.Override != nil:
				c.ModelOverride = *sel.Override
				c.Model = *sel.Override
			case sel.Next != nil:
				c.Model = *sel.Next
			case sel.LastUsed != nil:
				c.Model = *sel.LastUsed
			}
		}
	case "contextPressure":
		// A full projection omits unknown fields, including the window.
		var pressure ContextPressure
		if json.Unmarshal(raw, &pressure) != nil {
			pressure = ContextPressure{}
		}
		c.Context = pressure
	case "permissions":
		_ = json.Unmarshal(raw, &c.Permission)
	case "plan":
		_ = json.Unmarshal(raw, &c.Plan)
	case "goal":
		c.Goal = GoalState{}
		_ = json.Unmarshal(raw, &c.Goal)
	case "inbox":
		var in struct {
			Held     []Message `json:"route-held"`
			NextTurn []Message `json:"next-turn"`
			NextStep []Message `json:"next-step"`
		}
		if json.Unmarshal(raw, &in) == nil {
			c.Held = in.Held
			c.QueueHead = ""
			c.Queued = c.Queued[:0]
			// Only the user's own prompts are "queued" (dsh ChatView filters
			// source.kind === 'user'); subagent reports and reminders also
			// ride the inbox but are agent plumbing.
			for _, m := range append(in.NextStep, in.NextTurn...) {
				if m.Source.Kind != "user" {
					continue
				}
				if c.QueueHead == "" {
					c.QueueHead = m.ID
				}
				text := m.Text()
				if text == "" {
					text = "[附件]"
				}
				c.Queued = append(c.Queued, text)
			}
		}
	}
}

// AddLocal appends a client-only row (help output, local errors). It is
// not durable: a re-attach replays only the session log.
func (c *Conversation) AddLocal(kind ItemKind, text string) {
	c.localSeq++
	c.push(&Item{Key: fmt.Sprintf("local%d", c.localSeq), Kind: kind, Text: text})
	c.revision++
}

// decodeTitle reads a title projection value: a bare string or an object
// carrying {title}.
func decodeTitle(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Title string `json:"title"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Title
	}
	return ""
}

// Apply folds one durable event. Events at or before the cursor are
// ignored (snapshot / live overlap).
func (c *Conversation) Apply(ev Event) {
	if ev.Seq <= c.Cursor {
		return
	}
	c.Cursor = ev.Seq
	c.revision++
	if c.IncludeArtifacts {
		c.recordChildEvent(ev)
	}
	switch ev.Type {
	case "user/message":
		c.onUserMessage(ev)
	case "turn/start":
		c.TurnOutcome = ""
		c.Running = true
		c.TurnStarted = ev.Time
		var d struct{ Turn int }
		_ = json.Unmarshal(ev.Data, &d)
		c.execution = executionState{turn: d.Turn}
		if c.IncludeArtifacts && d.Turn > 0 {
			if c.TurnTimings == nil {
				c.TurnTimings = make(map[int]TurnTiming)
			}
			c.TurnTimings[d.Turn] = TurnTiming{StartSeq: ev.Seq, Started: ev.Time}
		}
	case "step/start", "request/header", "step/end":
		c.execution.boundary(ev)
	case "turn/end":
		c.execution = executionState{}
		c.onTurnEnd(ev)
	case "assistant/chunk":
		c.onChunk(ev)
	case "request/context":
		c.ContextRoute = ModelRef{}
		_ = json.Unmarshal(ev.Data, &c.ContextRoute)
		c.ContextInput = 0
	case "assistant/message":
		c.onAssistantMessage(ev)
	case "tool/call":
		c.onToolCall(ev)
	case "tool/result":
		c.onToolResult(ev)
	case "workspace/changes":
		var d struct {
			Turn  int
			Total *int
		}
		_ = json.Unmarshal(ev.Data, &d)
		c.ChangeSeq, c.ChangeTurn, c.ChangeFailureTurn = ev.Seq, d.Turn, 0
		if c.IncludeArtifacts {
			c.push(&Item{Kind: ItemChanges, Key: key(ev.Seq, 0), Turn: d.Turn, ChangeSeq: ev.Seq, ChangeCount: d.Total})
		}
	case "workspace/changes-failed":
		var d struct{ Turn int }
		if json.Unmarshal(ev.Data, &d) == nil && d.Turn > 0 {
			c.ChangeFailureTurn = d.Turn
			if c.IncludeArtifacts {
				c.push(&Item{Kind: ItemChanges, Key: key(ev.Seq, 0), Turn: d.Turn, ChangeFailed: true})
			}
		}
	case "deliverables/presented":
		if c.IncludeArtifacts {
			var d struct {
				Turn  int
				Files []PresentedFile
			}
			if json.Unmarshal(ev.Data, &d) == nil && len(d.Files) > 0 {
				c.push(&Item{Kind: ItemDeliverables, Key: key(ev.Seq, 0), Turn: d.Turn, Files: d.Files})
			}
		}
	case "todo/write":
		var d struct {
			Todos []Todo `json:"todos"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			c.Todos = d.Todos
		}
	case "session/title":
		var d struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.Title != "" {
			c.Title = d.Title
		}
	case "command/run":
		var d struct {
			CommandID string `json:"commandId"`
			Name      string `json:"name"`
			Args      string `json:"args"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			line := "/" + d.Name
			if strings.TrimSpace(d.Args) != "" {
				line += " " + strings.TrimSpace(d.Args)
			}
			it := &Item{Key: key(ev.Seq, 0), Kind: ItemCommand, Text: line}
			c.commands[d.CommandID] = it
			c.push(it)
		}
	case "command/done":
		var d struct {
			CommandID string `json:"commandId"`
			Kind      string `json:"kind"`
			Text      string `json:"text"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			if it := c.commands[d.CommandID]; it != nil {
				it.Detail = d.Text
				it.Failed = d.Kind == "error"
			}
		}
	case "compaction/start":
		c.Compacting = true
	case "compaction/end":
		c.Compacting = false
		var result struct{ Error string }
		if !c.IncludeArtifacts || json.Unmarshal(ev.Data, &result) != nil {
			return
		}
		text := "已压缩上下文"
		if result.Error != "" {
			text = "上下文压缩失败 · " + result.Error
		} else {
			c.ContextInput = 0
		}
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Compaction: true, Text: text})
	case "compaction/summary":
		c.ContextInput = 0
		if !c.IncludeArtifacts {
			c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "Conversation compacted"})
		}
	}
}

func key(seq int64, i int) string { return fmt.Sprintf("e%d.%d", seq, i) }

func (c *Conversation) push(it *Item) { c.Items = append(c.Items, it) }

func (c *Conversation) onUserMessage(ev Event) {
	var m Message
	if json.Unmarshal(ev.Data, &m) != nil {
		return
	}
	text := m.Text()
	switch m.Source.Kind {
	case "user", "":
		item := &Item{Key: key(ev.Seq, 0), Kind: ItemUser, Text: text, ForkAt: c.lastTurnEnd}
		if c.IncludeArtifacts {
			for _, block := range m.Content {
				switch block.Type {
				case "image":
					item.Attachments = append(item.Attachments, "图片")
				case "file":
					if block.Attachment.Name != "" {
						item.Attachments = append(item.Attachments, block.Attachment.Name)
					}
				}
			}
		}
		c.push(item)
	case "schedule":
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "⏰ " + firstLine(text)})
	case "tool":
		// Tool results ride tool/result.
	case "agent-message":
		// send_message between adjacent agents: a lead-in block ("Agent
		// <id> sent a message: ") followed by the message itself.
		var b strings.Builder
		for _, blk := range m.Content {
			if blk.Type == "text" {
				b.WriteString(blk.Text)
			}
		}
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "[agent-message] " + firstLine(b.String())})
	default:
		label := m.Source.Plugin
		if label == "" {
			label = m.Source.Kind
		}
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "[" + label + "] " + firstLine(text)})
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

func (c *Conversation) onTurnEnd(ev Event) {
	c.Running = false
	c.lastTurnEnd = ev.Seq
	c.TurnEnded = ev.Time
	c.dropLive()
	var d struct {
		Turn   int
		Reason struct {
			Kind  string   `json:"kind"`
			Error *Failure `json:"error,omitempty"`
		} `json:"reason"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return
	}
	c.TurnOutcome = d.Reason.Kind
	if c.IncludeArtifacts && d.Turn > 0 {
		if c.TurnTimings == nil {
			c.TurnTimings = make(map[int]TurnTiming)
		}
		timing := c.TurnTimings[d.Turn]
		timing.Ended, timing.Completed = ev.Time, d.Reason.Kind == "completed"
		c.TurnTimings[d.Turn] = timing
	}
	switch d.Reason.Kind {
	case "cancelled": //nolint:misspell // wire enum (TurnReasonCancelled)
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "Interrupted by user"})
	case "error":
		msg := "model request failed"
		if d.Reason.Error != nil && d.Reason.Error.Message != "" {
			msg = d.Reason.Error.Message
			if strings.Contains(msg, "HTTP ") || strings.Contains(msg, "网络连接失败") || strings.Contains(msg, "API 地址格式错误") {
				msg = "请求失败 · " + msg
			}
		}
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemError, Text: msg})
	case "max-tokens":
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "Response stopped: output token limit reached"})
	case "blocked":
		c.push(&Item{Key: key(ev.Seq, 0), Kind: ItemNotice, Text: "Turn blocked before the model request"})
	}
	if c.IncludeArtifacts && d.Turn > 0 {
		// Present calls can finish before the final assistant message.
		// Keep their cards attached to the completed round.
		start := len(c.Items)
		var cards []*Item
		for start > 0 {
			it := c.Items[start-1]
			if it.Turn > 0 && it.Turn != d.Turn {
				break
			}
			start--
		}
		tail := slices.DeleteFunc(c.Items[start:], func(it *Item) bool {
			if it.Kind != ItemDeliverables || it.Turn != d.Turn {
				return false
			}
			cards = append(cards, it)
			return true
		})
		c.Items = append(c.Items[:start+len(tail)], cards...)
	}
}

// onChunk folds one durable assistant/chunk into the in-flight step rows.
func (c *Conversation) onChunk(ev Event) {
	var d struct {
		Turn  int         `json:"turn"`
		Step  int         `json:"step"`
		Chunk StreamChunk `json:"chunk"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return
	}
	if d.Turn != c.liveTurn || d.Step != c.liveStep {
		c.dropLive()
		c.liveTurn, c.liveStep = d.Turn, d.Step
	}
	ch := d.Chunk
	c.execution.chunk(d.Turn, d.Step, ch)
	switch ch.Type {
	case "block-start":
		it := &Item{Key: fmt.Sprintf("l%d.%d.%d", d.Turn, d.Step, ch.Index), Streaming: true, Turn: d.Turn, Step: d.Step, Started: ev.Time}
		switch ch.BlockType {
		case "reasoning":
			it.Kind = ItemThinking
		case "tool-call":
			it.Kind = ItemTool
			it.Tool = &ToolCall{CallID: ch.ID, Name: ch.Name, Status: ToolPending}
		default:
			it.Kind = ItemAssistant
		}
		c.live[ch.Index] = it
		c.push(it)
	case "text-delta", "reasoning-delta":
		if it := c.live[ch.Index]; it != nil {
			it.Text += ch.Text
		}
	case "tool-call-delta":
		it := c.live[ch.Index]
		if it == nil {
			it = &Item{Key: fmt.Sprintf("l%d.%d.%d", d.Turn, d.Step, ch.Index), Kind: ItemTool, Streaming: true, Turn: d.Turn, Step: d.Step, Tool: &ToolCall{Status: ToolPending}}
			c.live[ch.Index] = it
			c.push(it)
		}
		if it.Tool != nil {
			if ch.ID != "" {
				it.Tool.CallID = ch.ID
			}
			if ch.Name != "" {
				it.Tool.Name = ch.Name
			}
			it.Tool.Args += ch.ArgumentsDelta
		}
	case "block-end":
		if it := c.live[ch.Index]; it != nil {
			it.Streaming = false
			if it.Kind == ItemThinking && it.Started > 0 && ev.Time >= it.Started {
				it.ThinkMs = ev.Time - it.Started
			}
			if b := ch.Block; b != nil {
				switch b.Type {
				case "text", "reasoning":
					if b.Text != "" {
						it.Text = b.Text
					}
				case "tool-call":
					if it.Tool != nil {
						it.Tool.CallID, it.Tool.Name, it.Tool.Args = b.ID, b.Name, b.Arguments
					}
				}
			}
		}
	case "usage":
		if ch.Usage != nil {
			c.Usage = *ch.Usage
		}
	}
}

// liveThinkMs lists the in-flight reasoning blocks' durations in block
// order, so the durable message rows that replace them keep their timing.
func (c *Conversation) liveThinkMs() []int64 {
	idx := make([]int, 0, len(c.live))
	for i, it := range c.live {
		if it.Kind == ItemThinking {
			idx = append(idx, i)
		}
	}
	sort.Ints(idx)
	out := make([]int64, len(idx))
	for n, i := range idx {
		out[n] = c.live[i].ThinkMs
	}
	return out
}

// dropLive removes the in-flight step rows from the transcript.
func (c *Conversation) dropLive() {
	if len(c.live) == 0 {
		return
	}
	drop := make(map[*Item]bool, len(c.live))
	for _, it := range c.live {
		drop[it] = true
	}
	kept := c.Items[:0]
	for _, it := range c.Items {
		if !drop[it] {
			kept = append(kept, it)
		}
	}
	for i := len(kept); i < len(c.Items); i++ {
		c.Items[i] = nil
	}
	c.Items = kept
	c.live = map[int]*Item{}
}

func (c *Conversation) onAssistantMessage(ev Event) {
	c.ContextInput = 0
	var d struct {
		Usage   TokenUsage
		Turn    int     `json:"turn"`
		Step    int     `json:"step"`
		Message Message `json:"message"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return
	}
	if c.execution.matches(d.Turn, d.Step) {
		c.execution.phase = Processing
	}
	c.ContextInput = d.Usage.InputTokens + d.Usage.CacheReadTokens + d.Usage.CacheWriteTokens
	thinkMs := c.liveThinkMs()
	c.dropLive()
	for i, b := range d.Message.Content {
		it := &Item{Key: key(ev.Seq, i), Turn: d.Turn, Step: d.Step}
		switch b.Type {
		case "reasoning":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			it.Kind, it.Text = ItemThinking, b.Text
			if len(thinkMs) > 0 {
				it.ThinkMs, thinkMs = thinkMs[0], thinkMs[1:]
			}
		case "text":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			it.Kind, it.Text = ItemAssistant, b.Text
		case "tool-call":
			pos := toolPosition{d.Turn, d.Step, b.ID}
			if existing := c.tools[pos]; existing != nil {
				continue
			}
			it.Kind = ItemTool
			it.Tool = &ToolCall{CallID: b.ID, Name: b.Name, Args: b.Arguments, Status: ToolRunning}
			if b.ID != "" {
				c.tools[pos] = it
			}
		default:
			continue
		}
		c.push(it)
	}
}

func (c *Conversation) onToolCall(ev Event) {
	var d struct {
		Turn, Step int
		CallID     string `json:"callId"`
		Name       string `json:"name"`
		Arguments  string `json:"arguments"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return
	}
	if c.IncludeArtifacts && d.Name == "workflow" && d.CallID != "" {
		c.ChildEvents = append(c.ChildEvents, ChildEvent{Kind: ev.Type, Turn: d.Turn, Step: d.Step, CallID: d.CallID})
	}
	pos := toolPosition{d.Turn, d.Step, d.CallID}
	it := c.toolAt(pos)
	if it == nil {
		it = &Item{Key: key(ev.Seq, 0), Kind: ItemTool, Turn: d.Turn, Step: d.Step, Tool: &ToolCall{CallID: d.CallID}}
		if d.CallID != "" {
			c.tools[pos] = it
		}
		c.push(it)
	}
	it.Tool.Name = d.Name
	if d.Arguments != "" {
		it.Tool.Args = d.Arguments
	}
	if it.Tool.Status == ToolPending {
		it.Tool.Status = ToolRunning
	}
	if c.execution.matches(d.Turn, d.Step) && it.Tool.Status == ToolRunning {
		if c.execution.tools == nil {
			c.execution.tools = make(map[string]*ToolCall)
		}
		c.execution.tools[d.CallID] = it.Tool
		c.execution.phase = Processing
	}
}

func (c *Conversation) onToolResult(ev Event) {
	var d struct {
		Turn, Step int
		CallID     string          `json:"callId"`
		Name       string          `json:"name"`
		Message    Message         `json:"message"`
		Value      json.RawMessage `json:"value"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return
	}
	pos := toolPosition{d.Turn, d.Step, d.CallID}
	it := c.toolAt(pos)
	if it == nil {
		it = &Item{Key: key(ev.Seq, 0), Kind: ItemTool, Turn: d.Turn, Step: d.Step, Tool: &ToolCall{CallID: d.CallID, Name: d.Name}}
		if d.CallID != "" {
			c.tools[pos] = it
		}
		c.push(it)
	}
	if c.execution.matches(d.Turn, d.Step) {
		delete(c.execution.tools, d.CallID)
		c.execution.phase = Processing
	}
	// Two result shapes: a role:"tool" message whose content is the
	// result text (isError on the message), or a tool-result block
	// nesting the content (isError on the block).
	failed := d.Message.IsError
	var out []string
	for _, b := range d.Message.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				out = append(out, b.Text)
			}
		case "tool-result":
			failed = failed || b.IsError
			for _, inner := range b.Content {
				if inner.Type == "text" && inner.Text != "" {
					out = append(out, inner.Text)
				}
			}
		}
	}
	var v struct {
		Error string `json:"error"`
	}
	if len(d.Value) > 0 && json.Unmarshal(d.Value, &v) == nil && v.Error != "" {
		failed = true
	}
	it.Tool.Output = strings.Join(out, "\n")
	it.Tool.Value = d.Value
	it.Tool.Status = ToolDone
	if failed {
		it.Tool.Status = ToolFailed
	}
	if c.IncludeArtifacts && d.CallID != "" && (it.Tool.Name == "workflow" || it.Tool.Name == "subagent") {
		c.recordChildResult(it, failed)
	}
}
