// Package commandcompact registers the /compact slash command. The
// handler delegates to `ctx.compaction.CompactNow(agent, ...)` after
// resolving the agent from the receiving session's id (dsh:
// command-compact).
//
// When no live agent is mounted for the receiving session (e.g. a
// session that's only on disk and has not been resumed), the command
// fails with a concise human-only error — the same condition dsh
// surfaces as `ManualCompactionError.code === 'busy'`.
package commandcompact

import (
	"context"
	"errors"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/compaction"
	compactionbasic "go-harness/core/compaction-basic"
	"go-harness/interaction/commands"
)

// PluginName is the cordis plugin name.
const PluginName = "command-compact"

// usage is the lone-argument error text (dsh command-compact USAGE).
const usage = "Usage: /compact (no arguments)"

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"commands", "compaction", "agents"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		return fmt.Errorf("%s: commands service missing", PluginName)
	}
	engine, ok := cordis.GetAs[*compactionbasic.Engine](ctx, "compaction")
	if !ok {
		return fmt.Errorf("%s: compaction service missing", PluginName)
	}
	agents, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		return fmt.Errorf("%s: agents service missing", PluginName)
	}
	_, err := rt.Register(commands.CommandDefinition{
		Name:        "compact",
		Description: "Compact older conversation history",
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			if inv.RawInput != "" {
				return commands.CommandResult{
					Kind: commands.ResultError,
					Text: usage,
				}, nil
			}
			a, ok := agents.Get(inv.SessionID)
			if !ok {
				return commands.CommandResult{
					Kind: commands.ResultError,
					Text: "Compaction is unavailable because no live agent is mounted for this session. Resume the session first.",
				}, nil
			}
			res, err := engine.CompactNow(a, context.Background(), inv.CommandID)
			if err != nil {
				var manualErr *compaction.ManualCompactionError
				if errors.As(err, &manualErr) {
					return commands.CommandResult{
						Kind: commands.ResultError,
						Text: renderManualError(manualErr.Code),
					}, nil
				}
				return commands.CommandResult{
					Kind: commands.ResultError,
					Text: err.Error(),
				}, nil
			}
			if res == nil {
				return commands.CommandResult{
					Kind: commands.ResultSuccess,
					Text: "No compactable history yet.",
				}, nil
			}
			return commands.CommandResult{
				Kind:           commands.ResultSuccess,
				Text:           fmt.Sprintf("Compacted %d history items (~%d tokens).", len(res.ShadowedSeqs), res.ShadowedTokenCount),
				SourceEventSeq: res.SummarySeq,
			}, nil
		},
	})
	if err != nil {
		return fmt.Errorf("%s: register /compact: %w", PluginName, err)
	}
	return nil
}

// renderManualError maps a ManualCompactionErrorCode to one concise
// human-only outcome (dsh command-compact expectedFailure).
func renderManualError(code compaction.ManualCompactionErrorCode) string {
	switch code {
	case compaction.CodeBusy:
		return "Compaction is unavailable because this process has an active compaction, or the agent is not idle."
	case compaction.CodeCancelled:
		return "Compaction canceled."
	case compaction.CodeChanged:
		return "The history selected for compaction changed before it could be replaced. The conversation is unchanged; the attempt is recorded in the session log."
	case compaction.CodeSummary:
		return "Compaction could not produce a useful summary. The conversation is unchanged; the attempt is recorded in the session log."
	case compaction.CodeCommit:
		return "Compaction did not finish cleanly; some session history may have changed. Inspect the current session state before retrying."
	case compaction.CodePersistence:
		return "Compaction finished, but the session could not be saved."
	default:
		return fmt.Sprintf("Compaction failed: %s.", code)
	}
}

func init() { loader.Register(PluginName, Plugin()) }
