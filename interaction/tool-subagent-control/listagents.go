// The globally named `list_agents` tool (the Go port of
// @deepseek-ai/dsh-tool-subagent-control/list-agents): a thin model-facing
// adapter over ctx.subagents.listChildren() and, for the `descendants`
// scope, ctx.subagents.listDescendants(). It stays separately loadable
// from the root send_message plugin so a deployment can register
// continuation delivery without exposing discovery.
package toolsubagentcontrol

import (
	"context"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/subagent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// listAgentsEntry is one model-facing entry (dsh ListAgentsEntry).
type listAgentsEntry struct {
	Kind   string `json:"kind"` // child | diagnostic
	ID     string `json:"id"`
	Label  string `json:"label,omitempty"`
	Status string `json:"status,omitempty"` // running | idle | ready
	Parent string `json:"parent,omitempty"`
	Depth  int    `json:"depth,omitempty"`
	Reason string `json:"reason,omitempty"` // corrupt | unsupported | unavailable
}

// ListAgentsPlugin registers the list_agents tool.
func ListAgentsPlugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-subagent-list-agents",
		Inject: []string{"tools", "subagents", "agents"},
		Apply: func(ctx *cordis.Context, config any) error {
			toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("tool-subagent-list-agents: tools service missing")
			}
			subs, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("tool-subagent-list-agents: subagents service missing")
			}
			registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				return fmt.Errorf("tool-subagent-list-agents: agents service missing")
			}

			dispose, err := toolls.Register(&tools.ToolDefinition{
				Name: "list_agents",
				Description: "List your continuable background subagents by durable id and label. Use it to recall which ones " +
					"you started, not to poll for completion — you are told when one finishes. Status comes from the live " +
					"registry: running means the agent is working right now, idle means it is loaded but between turns " +
					"(it may be waiting on agents it started), and ready means it exists only in storage — resumable, not " +
					"terminal, and not a result waiting to be collected; a `send_message` starts a new turn on the same " +
					"conversation, and a direct child remains a `send_message` candidate in every status. The snapshot is not a delivery " +
					"promise — `send_message` performs the authoritative check and may still fail. Children that could " +
					"not be read are reported as diagnostics instead of being silently dropped. Scope `descendants` " +
					"walks the whole tree below you in stable pre-order, annotating each entry with its durable direct-parent " +
					"session id and depth. You may use `send_message` only for depth-1 entries; deeper entries are " +
					"candidates for `interrupt_agent` only.",
				Parameters: losslessjson.MustUnmarshal([]byte(`{
					"type":"object",
					"properties":{"scope":{"type":"string","enum":["children","descendants"],"description":"children (default) lists direct children only; descendants walks the complete tree below you."}}
				}`)),
				Execute: func(signal context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					parent, ok := registry.Get(rc.AgentID)
					if !ok {
						return nil, fmt.Errorf("list_agents requires a calling agent (exec.agent was undefined)")
					}
					rec, _ := args.(map[string]any)
					scope, _ := rec["scope"].(string)
					if scope == "" {
						scope = "children"
					}
					var entries []listAgentsEntry
					if scope == "descendants" {
						rows, err := subs.ListDescendants(parent.ID())
						if err != nil {
							return nil, err
						}
						for _, row := range rows {
							if entry := projectListEntry(registry, row.SubagentListEntry, row.ParentID, row.Depth); entry != nil {
								entries = append(entries, *entry)
							}
						}
					} else {
						rows, err := subs.ListChildren(parent.ID())
						if err != nil {
							return nil, err
						}
						for _, row := range rows {
							if entry := projectListEntry(registry, row, "", 0); entry != nil {
								entries = append(entries, *entry)
							}
						}
					}
					raw, err := losslessjson.Marshal(entries)
					if err != nil {
						return nil, err
					}
					value, err := losslessjson.Unmarshal(raw)
					if err != nil {
						return nil, err
					}
					return value, nil
				},
				Render: func(args losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
					arr, _ := value.([]any)
					if len(arr) == 0 {
						return []llm.ContentBlock{llm.NewTextBlock("(no subagents)")}, nil
					}
					rec, _ := args.(map[string]any)
					scope, _ := rec["scope"].(string)
					var lines []string
					for _, raw := range arr {
						m, _ := raw.(map[string]any)
						at := ""
						if scope == "descendants" {
							at = fmt.Sprintf(" parent=%v depth=%v", m["parent"], m["depth"])
						}
						if m["kind"] == "child" {
							lines = append(lines, fmt.Sprintf("%v [%v]%s — %v", m["id"], m["status"], at, m["label"]))
						} else {
							lines = append(lines, fmt.Sprintf("%v [diagnostic: %v]%s", m["id"], m["reason"], at))
						}
					}
					return []llm.ContentBlock{llm.NewTextBlock(strings.Join(lines, "\n"))}, nil
				},
			})
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					dispose()
					return nil
				}, nil
			})
		},
	}
}

// projectListEntry projects one service row into the model-facing entry,
// omitting one-shot children (dsh project).
func projectListEntry(registry *agent.AgentRegistry, row subagent.SubagentListEntry, parent string, depth int) *listAgentsEntry {
	if row.Kind == "diagnostic" {
		return &listAgentsEntry{Kind: "diagnostic", ID: row.ID, Reason: row.Reason, Parent: parent, Depth: depth}
	}
	// One-shot children cannot be continued by send_message, so the model
	// never selects them; discovery still traversed them for descendants.
	if row.Mode != subagent.DescriptorModeContinuable {
		return nil
	}
	status := "ready"
	if live, ok := registry.Get(row.ID); ok {
		if live.Status() == "running" {
			status = "running"
		} else {
			status = "idle"
		}
	}
	return &listAgentsEntry{Kind: "child", ID: row.ID, Label: row.Label, Status: status, Parent: parent, Depth: depth}
}

func init() { loader.Register("tool-subagent-list-agents", ListAgentsPlugin()) }
