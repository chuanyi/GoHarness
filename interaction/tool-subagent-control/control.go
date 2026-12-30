// Package toolsubagentcontrol is the Go port of
// @deepseek-ai/dsh-tool-subagent-control: the globally named
// `send_message` and `interrupt_agent` tools — thin model-facing adapters
// over ctx.subagents.sendMessage() and ctx.subagents.interrupt(). They
// perform no lifecycle routing of their own (residency, cold resume, and
// interrupt authorization belong to the subagent service) and live apart
// from the provider-bound tool-subagent instances so multiple delegation
// tools share one control API. The `list_agents` tool arrives in
// listagents.go (the listing step).
package toolsubagentcontrol

import (
	"context"
	"encoding/json"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/subagent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Plugin registers the send_message and interrupt_agent tools (dsh
// tool-subagent-control).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-subagent-control",
		Inject: []string{"tools", "subagents"},
		Apply: func(ctx *cordis.Context, config any) error {
			toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("tool-subagent-control: tools service missing")
			}
			subs, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("tool-subagent-control: subagents service missing")
			}
			registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				return fmt.Errorf("tool-subagent-control: agents service missing")
			}

			sendMessage, err := toolls.Register(subagent.MarkAdjacentAgentSendMessageTool(&tools.ToolDefinition{
				Name: "send_message",
				Description: "Send a message to an agent. A working agent receives it at its next step; an idle agent starts a new turn with it. " +
					"Returns delivery confirmation, not the agent's answer.",
				// 根必须是 type:"object"（DeepSeek 端点要求；dsh
				// defineTool 的线缆生成语义）。
				Parameters: mustValue(map[string]any{
					"type": "object",
					"properties": map[string]any{
						"agent_id": map[string]any{
							"type":        "string",
							"description": "The agent id of your direct continuable child, or your direct parent when you are a resident continuable child.",
						},
						"message": map[string]any{
							"type":        "string",
							"description": "The message to deliver to the agent.",
						},
					},
					"required": []any{"agent_id", "message"},
				}),
				Execute: func(signal context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					sender, ok := registry.Get(rc.AgentID)
					if !ok {
						return nil, fmt.Errorf("send_message requires a calling agent (exec.agent was undefined)")
					}
					rec, _ := args.(map[string]any)
					messageID, err := subs.SendMessage(sender, str(rec["agent_id"]),
						[]llm.ContentBlock{llm.NewTextBlock(str(rec["message"]))}, signal)
					if err != nil {
						return nil, err
					}
					return map[string]any{"messageId": messageID}, nil
				},
				Render: func(args losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
					rec, _ := args.(map[string]any)
					return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("message delivered to agent %s", str(rec["agent_id"])))}, nil
				},
			}))
			if err != nil {
				return err
			}

			interrupt, err := toolls.Register(&tools.ToolDefinition{
				Name: "interrupt_agent",
				Description: "Ask a subagent to stop its current work. This call returns without waiting for it to stop. " +
					"You can continue a direct child's conversation later with send_message. " +
					"Subagents it started will keep running.",
				Parameters: mustValue(map[string]any{
					"type": "object",
					"properties": map[string]any{
						"agent_id": map[string]any{
							"type":        "string",
							"description": "The id of an agent created under you: your direct child or a deeper descendant.",
						},
					},
					"required": []any{"agent_id"},
				}),
				Execute: func(signal context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					caller, ok := registry.Get(rc.AgentID)
					if !ok {
						return nil, fmt.Errorf("interrupt_agent requires a calling agent (exec.agent was undefined)")
					}
					rec, _ := args.(map[string]any)
					// 服务按目标的记录 lineage 授权确切的 live caller；工具
					// 本身不加任何权威。
					if err := subs.Interrupt(str(rec["agent_id"]), subagent.SubagentInterruptAuthority{Kind: "ancestor", Agent: caller}); err != nil {
						return nil, err
					}
					return map[string]any{"accepted": true}, nil
				},
				Render: func(args losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
					rec, _ := args.(map[string]any)
					return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("interrupt requested for agent %s", str(rec["agent_id"])))}, nil
				},
			})
			if err != nil {
				sendMessage()
				return err
			}

			return ctx.Effect(func() (func() error, error) {
				return func() error {
					interrupt()
					sendMessage()
					return nil
				}, nil
			})
		},
	}
}

func mustValue(v any) losslessjson.Value {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	out, err := losslessjson.Unmarshal(raw)
	if err != nil {
		panic(err)
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func init() { loader.Register("tool-subagent-control", Plugin()) }
