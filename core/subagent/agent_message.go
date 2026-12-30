package subagent

import (
	"encoding/json"
	"fmt"
	"sync"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// Adjacent-Agent messaging (dsh continuation-messages.ts + internal.ts):
// one `send_message` tool carries model-authored messages both ways
// between a parent and its direct continuable children.

// createAgentMessage builds the durable representation of one
// model-authored message between adjacent Agents (dsh createAgentMessage):
// a lead-in naming the sender, then the sender's content.
func createAgentMessage(sender agent.Agent, content []llm.ContentBlock) llm.Message {
	return llm.NewMessage(
		llm.RoleUser,
		append([]llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("Agent %s sent a message: ", sender.ID()))}, content...),
		agentMessageSource(sender),
	)
}

// agentMessageSource is the attribution of one adjacent-Agent message (dsh
// AgentMessageSource).
func agentMessageSource(sender agent.Agent) llm.Source {
	return llm.Source{Kind: llm.SourceAgentMessage, Form: llm.SourceFormRelay, SenderSessionID: sender.ID()}
}

// withContinuableReturnGuidance appends the return instruction to a
// continuable child's initial task (dsh withContinuableReturnGuidance,
// verbatim text).
func withContinuableReturnGuidance(parentID string, prompt []llm.ContentBlock) []llm.ContentBlock {
	encoded, _ := json.Marshal(parentID)
	id := string(encoded)
	return append(append([]llm.ContentBlock(nil), prompt...), llm.NewTextBlock(
		"Your parent agent id is "+id+". Before you finish, send your result to that agent with "+
			"send_message({ agent_id: "+id+", message: \"<self-contained result>\" }). The parent shares "+
			"your workspace but does not automatically receive your transcript, tool output, or reasoning. Send "+
			"earlier messages as well when a finding changes what the parent should do next; sending a message "+
			"does not end your turn."))
}

// adjacentSendMessageTools holds the definitions marked as the standard
// adjacent-Agent `send_message` (dsh's private symbol property).
var adjacentSendMessageTools sync.Map // *tools.ToolDefinition → struct{}

// MarkAdjacentAgentSendMessageTool brands def as the standard adjacent-Agent
// messaging tool (dsh markAdjacentAgentSendMessageTool).
func MarkAdjacentAgentSendMessageTool(def *tools.ToolDefinition) *tools.ToolDefinition {
	adjacentSendMessageTools.Store(def, struct{}{})
	return def
}

// IsAdjacentAgentSendMessageTool reports whether def is the branded standard
// tool — a deployment's same-named replacement does not count (dsh
// isAdjacentAgentSendMessageTool).
func IsAdjacentAgentSendMessageTool(def *tools.ToolDefinition) bool {
	if def == nil {
		return false
	}
	_, ok := adjacentSendMessageTools.Load(def)
	return ok
}

// toolResolver is the per-agent tool view (scoped overlays + allow/deny),
// the Go form of dsh `tools.get(name, agent)`.
type toolResolver interface {
	ResolveTool(name string) *tools.ToolDefinition
}

// seesAdjacentSendMessage reports whether a resolves `send_message` to the
// standard adjacent-Agent tool.
func seesAdjacentSendMessage(a agent.Agent) bool {
	r, ok := a.(toolResolver)
	return ok && IsAdjacentAgentSendMessageTool(r.ResolveTool("send_message"))
}
