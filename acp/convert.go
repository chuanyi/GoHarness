package acphost

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"go-harness/tui/client"
)

// maxToolOutput bounds the tool result text carried in tool_call_update.
const maxToolOutput = 4000

// promptParts converts ACP prompt blocks to session.prompt content: text
// as is, embedded text resources and resource links as text (the agent
// reads linked files with its own tools). Images are not advertised.
func promptParts(blocks []acp.ContentBlock) []client.PromptPart {
	var parts []client.PromptPart
	for _, b := range blocks {
		switch {
		case b.Text != nil:
			if b.Text.Text != "" {
				parts = append(parts, client.PromptPart{Type: "text", Text: b.Text.Text})
			}
		case b.Resource != nil && b.Resource.Resource.TextResourceContents != nil:
			r := b.Resource.Resource.TextResourceContents
			parts = append(parts, client.PromptPart{Type: "text", Text: "<resource uri=\"" + r.Uri + "\">\n" + r.Text + "\n</resource>"})
		case b.ResourceLink != nil:
			parts = append(parts, client.PromptPart{Type: "text", Text: "[resource] " + b.ResourceLink.Name + " " + b.ResourceLink.Uri})
		}
	}
	return parts
}

// updates maps one live event of a running prompt to session/update.
func (s *session) updates(t *promptTurn, ev client.Event) []acp.SessionUpdate {
	switch ev.Type {
	case "assistant/message":
		var d struct {
			Message client.Message `json:"message"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		var out []acp.SessionUpdate
		for _, b := range d.Message.Content {
			switch b.Type {
			case "reasoning":
				if strings.TrimSpace(b.Text) != "" {
					out = append(out, acp.UpdateAgentThoughtText(b.Text))
				}
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					out = append(out, acp.UpdateAgentMessageText(b.Text))
				}
			case "tool-call":
				if b.ID != "" && !t.announced[b.ID] {
					t.announced[b.ID] = true
					out = append(out, startTool(b.ID, b.Name, b.Arguments, acp.ToolCallStatusPending))
				}
			}
		}
		return out
	case "tool/call":
		var d struct {
			CallID    string `json:"callId"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if json.Unmarshal(ev.Data, &d) != nil || d.CallID == "" {
			return nil
		}
		if !t.announced[d.CallID] {
			t.announced[d.CallID] = true
			return []acp.SessionUpdate{startTool(d.CallID, d.Name, d.Arguments, acp.ToolCallStatusInProgress)}
		}
		return []acp.SessionUpdate{acp.UpdateToolCall(acp.ToolCallId(d.CallID), acp.WithUpdateStatus(acp.ToolCallStatusInProgress))}
	case "tool/result":
		var d struct {
			CallID  string         `json:"callId"`
			Name    string         `json:"name"`
			Message client.Message `json:"message"`
		}
		if json.Unmarshal(ev.Data, &d) != nil || d.CallID == "" {
			return nil
		}
		text, failed := toolOutput(d.Message)
		status := acp.ToolCallStatusCompleted
		if failed {
			status = acp.ToolCallStatusFailed
		}
		var out []acp.SessionUpdate
		if !t.announced[d.CallID] {
			t.announced[d.CallID] = true
			info := s.calls[d.CallID]
			name := d.Name
			if name == "" {
				name = info.name
			}
			out = append(out, startTool(d.CallID, name, info.args, acp.ToolCallStatusInProgress))
		}
		opts := []acp.ToolCallUpdateOpt{acp.WithUpdateStatus(status)}
		if text != "" {
			opts = append(opts, acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(clip(text, maxToolOutput)))}))
		}
		return append(out, acp.UpdateToolCall(acp.ToolCallId(d.CallID), opts...))
	case "todo/write":
		var d struct {
			Todos []client.Todo `json:"todos"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		entries := make([]acp.PlanEntry, 0, len(d.Todos))
		for _, td := range d.Todos {
			st := acp.PlanEntryStatusPending
			switch td.Status {
			case "in_progress":
				st = acp.PlanEntryStatusInProgress
			case "completed":
				st = acp.PlanEntryStatusCompleted
			}
			entries = append(entries, acp.PlanEntry{Content: td.Content, Status: st, Priority: acp.PlanEntryPriorityMedium})
		}
		return []acp.SessionUpdate{acp.UpdatePlan(entries...)}
	}
	return nil
}

// startTool announces a tool call. _meta.toolName carries the harness
// tool name (MCP tools: mcp__<server>__<tool>), which clients use to
// recognize specific tools; title is the same name.
func startTool(id, name, args string, status acp.ToolCallStatus) acp.SessionUpdate {
	opts := []acp.ToolCallStartOpt{acp.WithStartKind(toolKind(name)), acp.WithStartStatus(status)}
	if v := rawArgs(args); v != nil {
		opts = append(opts, acp.WithStartRawInput(v))
	}
	u := acp.StartToolCall(acp.ToolCallId(id), name, opts...)
	u.ToolCall.Meta = map[string]any{"toolName": name}
	return u
}

// toolOutput reads a tool/result message: a role:"tool" message whose
// content is the text, or a tool-result block nesting it.
func toolOutput(m client.Message) (string, bool) {
	failed := m.IsError
	var out []string
	for _, b := range m.Content {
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
	return strings.Join(out, "\n"), failed
}

// rawArgs decodes a tool call's JSON arguments (nil when empty or not
// JSON: then the raw string).
func rawArgs(args string) any {
	if strings.TrimSpace(args) == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(args), &v) == nil {
		return v
	}
	return args
}

// toolKind classifies a harness tool for ACP clients.
func toolKind(name string) acp.ToolKind {
	n := strings.ToLower(name)
	if strings.HasPrefix(n, "mcp__") {
		return acp.ToolKindOther
	}
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(n, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("todo", "think", "plan"):
		return acp.ToolKindThink
	case has("bash", "pwsh", "shell", "terminal", "exec"):
		return acp.ToolKindExecute
	case has("str_replace", "edit", "write", "patch"):
		return acp.ToolKindEdit
	case has("grep", "glob", "search", "find"):
		return acp.ToolKindSearch
	case has("read", "view", "list_dir"):
		return acp.ToolKindRead
	case has("fetch", "download"):
		return acp.ToolKindFetch
	default:
		return acp.ToolKindOther
	}
}

// replayUpdates re-sends one stored event as conversation history
// (session/load): the people's messages and the agent's text.
func replayUpdates(ev client.Event) []acp.SessionUpdate {
	switch ev.Type {
	case "user/message":
		var m client.Message
		if json.Unmarshal(ev.Data, &m) != nil || m.Source.Kind != "user" {
			return nil
		}
		if text := m.Text(); strings.TrimSpace(text) != "" {
			return []acp.SessionUpdate{acp.UpdateUserMessageText(text)}
		}
	case "assistant/message":
		var d struct {
			Message client.Message `json:"message"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return nil
		}
		if text := d.Message.Text(); strings.TrimSpace(text) != "" {
			return []acp.SessionUpdate{acp.UpdateAgentMessageText(text)}
		}
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
