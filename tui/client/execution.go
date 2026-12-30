package client

import "encoding/json"

// ExecutionPhase describes observed activity, not provider health.
type ExecutionPhase uint8

const (
	Processing ExecutionPhase = iota
	WaitingForReply
	Reasoning
	Generating
	PreparingTool
	RunningTool
)

type executionState struct {
	turn, step int
	phase      ExecutionPhase
	tools      map[string]*ToolCall
}

// Execution returns a single tool only when the current step has exactly one in flight.
func (c *Conversation) Execution() (ExecutionPhase, *ToolCall) {
	e := &c.execution
	if len(e.tools) > 1 {
		return RunningTool, nil
	}
	for _, tool := range e.tools {
		return RunningTool, tool
	}
	return e.phase, nil
}

func (e *executionState) matches(turn, step int) bool {
	return turn > 0 && turn == e.turn && step > 0 && step == e.step
}

func (e *executionState) boundary(ev Event) {
	var d struct{ Turn, Step int }
	if e.turn <= 0 || json.Unmarshal(ev.Data, &d) != nil || d.Turn != e.turn || d.Step <= 0 {
		return
	}
	switch ev.Type {
	case "step/start":
		*e = executionState{turn: d.Turn, step: d.Step}
	case "request/header":
		if e.matches(d.Turn, d.Step) {
			e.phase = WaitingForReply
		}
	case "step/end":
		if e.matches(d.Turn, d.Step) {
			*e = executionState{turn: d.Turn}
		}
	}
}

func (e *executionState) chunk(turn, step int, ch StreamChunk) {
	if !e.matches(turn, step) {
		return
	}
	switch ch.Type {
	case "reasoning-delta":
		if ch.Text != "" {
			e.phase = Reasoning
		}
	case "text-delta":
		if ch.Text != "" {
			e.phase = Generating
		}
	case "block-start":
		if ch.BlockType == "tool-call" {
			e.phase = PreparingTool
		}
	case "tool-call-delta":
		e.phase = PreparingTool
	case "block-end", "finish", "error":
		e.phase = Processing
	}
}
