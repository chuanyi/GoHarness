package pluginmanagercontroller

// The plugin_manager tool (dsh @deepseek-ai/dsh-plugin-manager/tools): the
// agent face of the same profile service. Declared verbatim; go-harness
// serves list_plugins / list_bundles / set_plugin and refuses the bundle
// and version-exemption actions it cannot perform. Every action requires
// danger-full-access or approval for this call (dsh approveEscalation).
// Mounted disabled by default, as in every dsh preset but Creator.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox"
	sandboxpolicy "go-harness/core/sandbox-policy"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// ToolPluginName is the cordis plugin name of the tool mount.
const ToolPluginName = "tool-plugin-manager"

// ToolName is the model-facing tool name.
const ToolName = "plugin_manager"

// toolDescription is dsh verbatim.
const toolDescription = "List plugins or bundles in the current profile, enable or disable them, install a bundle, or remove an installed bundle. Every action requires danger-full-access permission or approval for this call. Approval does not change the session permission mode. Changes affect every session in this profile. List first to obtain exact identifiers. Package installation can execute allowed build scripts. Live profiles apply changes immediately; startup profiles require restart. Incompatible DSH peer dependencies block installation and activation. Version exemptions risk crashes and data loss: warn the user and obtain explicit permission for the exact plugin and runtime versions before granting one."

// toolParameters is dsh verbatim (JSON-schema form).
const toolParameters = `{"type":"object","properties":{` +
	`"action":{"type":"string","enum":["list_plugins","list_bundles","set_plugin","set_bundle","install_bundle","remove_bundle","list_version_exemptions","set_version_exemption"],"description":"Management operation."},` +
	`"target":{"type":"string","description":"Plugin entry id, bundle package name, or installation spec, according to action."},` +
	`"enabled":{"type":"boolean","description":"Required for set operations; defaults to true for installation. For set_version_exemption, true grants and false revokes."},` +
	`"runtimeVersion":{"type":"string","description":"For set_version_exemption: exact DSH version from list_version_exemptions. Target must be the manifest package-name@version, not an alias or version range."},` +
	`"acceptRisk":{"type":"boolean","description":"For granting an exemption: true only after warning the user about possible crashes and data loss and receiving explicit permission for this exact plugin/runtime pair. General installation permission is not enough."},` +
	`"approvedBuilds":{"type":"array","items":{"type":"string"},"description":"For install_bundle: pass names from pendingBuilds only after the user explicitly approves running their install scripts in the conversation. This grants persistent permission for this profile."},` +
	`"registry":{"type":"string","description":"For install_bundle: the npm registry URL asked first, when the user names one; otherwise the configured registry is asked, and its configured fallbacks while a registry is unreachable."},` +
	`"offset":{"type":"number","description":"Zero-based list offset; defaults to 0."},` +
	`"limit":{"type":"number","description":"List page size, from 1 to 100; defaults to 25."}` +
	`},"required":["action"]}`

func init() { loader.Register(ToolPluginName, ToolPlugin()) }

// ToolPlugin mounts the plugin_manager tool.
func ToolPlugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   ToolPluginName,
		Inject: []string{"tools", ServiceName, "sandboxPolicy"},
		Apply: func(ctx *cordis.Context, _ any) error {
			rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("%s: tools service missing", ToolPluginName)
			}
			c, ok := cordis.GetAs[*Controller](ctx, ServiceName)
			if !ok {
				return fmt.Errorf("%s: pluginManager service missing", ToolPluginName)
			}
			policy, _ := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy")
			approver := func() sandbox.Approver {
				asker, _ := cordis.GetAs[sandbox.EscalationAsker](ctx, "approval")
				return sandbox.ApproverOf(asker)
			}
			dispose, err := rt.Register(toolDefinition(c.prof, policy, approver))
			if err != nil {
				return fmt.Errorf("%s: register %s: %w", ToolPluginName, ToolName, err)
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error { dispose(); return nil }, nil
			})
		},
	}
}

func toolDefinition(prof *profile, policy *sandboxpolicy.Policy, approver func() sandbox.Approver) *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:         ToolName,
		Description:  toolDescription,
		Parameters:   losslessjson.MustUnmarshal([]byte(toolParameters)),
		DisplayTitle: "Manage profile plugins",
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			standing := sandbox.ModeReadOnly
			if policy != nil {
				standing = policy.ModeFor(rc.AgentID)
			}
			raw, _ := losslessjson.Marshal(args)
			if _, err := sandbox.ApproveEscalation(
				sandbox.EscalationRequest{
					RequestedMode: sandbox.ModeDangerFullAccess, EffectiveMode: standing, Subject: "plugin management operation",
					Justification: fmt.Sprintf("plugin_manager %s. Profile changes persist across sessions; installed Host code runs outside the workspace sandbox.", raw),
				},
				sandbox.EscalationApproval{Approver: approver(), AgentID: rc.AgentID, CallID: rc.CallID, ToolName: ToolName, Signal: ctx},
			); err != nil {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return runAction(prof, rec)
		},
		Render: func(_, value losslessjson.Value) ([]llm.ContentBlock, error) {
			text, _ := value.(string)
			return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
		},
	}
}

func runAction(prof *profile, rec map[string]any) (losslessjson.Value, error) {
	action, _ := rec["action"].(string)
	target, _ := rec["target"].(string)
	enabled, hasEnabled := rec["enabled"].(bool)
	switch action {
	case "list_plugins", "list_bundles":
		offset, okO := intArg(rec["offset"], 0)
		limit, okL := intArg(rec["limit"], 25)
		if !okO || !okL || offset < 0 || limit < 1 || limit > 100 {
			return nil, errors.New("offset must be a non-negative integer and limit must be an integer from 1 to 100")
		}
		var rows []any
		if action == "list_plugins" {
			for _, p := range prof.listPlugins() {
				rows = append(rows, p)
			}
		} else {
			for _, b := range prof.listBundles() {
				rows = append(rows, b)
			}
		}
		end := min(offset+limit, len(rows))
		entries := []any{}
		if offset < len(rows) {
			entries = rows[offset:end]
		}
		var next any
		if offset+len(entries) < len(rows) {
			next = offset + len(entries)
		}
		return jsonText(map[string]any{"entries": entries, "total": len(rows), "nextOffset": next})
	case "set_plugin":
		if target == "" || !hasEnabled {
			return nil, errors.New("target and enabled are required")
		}
		return jsonText(prof.setPluginEnabled(target, enabled))
	case "set_bundle", "remove_bundle":
		return jsonText(failedChange(map[string]string{"set_bundle": "enable", "remove_bundle": "remove"}[action], target))
	case "install_bundle":
		return jsonText(failedChange("install", target))
	case "list_version_exemptions":
		return jsonText(map[string]any{"exemptions": map[string]any{}, "warnings": []any{}})
	case "set_version_exemption":
		return jsonText(failedChange("install", target))
	}
	return nil, fmt.Errorf("unknown action %q", action)
}

func intArg(v any, def int) (int, bool) {
	switch n := v.(type) {
	case nil:
		return def, true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case float64:
		return int(n), n == float64(int(n))
	case int64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}

// jsonText is the tool's string output (dsh JSON.stringify of the result).
func jsonText(v any) (losslessjson.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}
