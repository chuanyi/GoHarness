// Package commandpermission registers the /permission slash command —
// the user-side runtime switch for the agent's permission preset
// (sandbox mode + approval policy). The companion model tool
// `permission_preset` lives in package
// `interaction/permission-presets` and is gated by approval; the
// slash form here is the same switch exposed to the Web composer's
// PermissionSelect dropdown (front-end packages/client/ui-conversation
// /PermissionSelect.tsx#submit → command(`/permission <id>`)).
//
// Wire path (frontend → backend):
//
//	PermissionSelect.submit(id)
//	  → session.command(`/permission <id>`)
//	    → commands.execute({sessionId, line})
//	      → typert session-controller/handleCommandsExecute
//	        → commands.Runtime.Execute(sess, line)
//	          → this handler
//	            → presets.Service.ApplyPreset(sessionID, preset)
//
// The companion projection broadcast (so the trigger label flips
// without a round-trip) is installed by the typert session-controller's
// SessionEvent bridge (host/typert/controllers/session-controller/
// plugin.go). Each `permission/preset`, `sandbox/mode`, and
// `approval/policy` knob event pushes one bare-`projection` frame
// carrying the recomputed `permissions` select.
package commandpermission

import (
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/interaction/commands"
	presets "go-harness/interaction/permission-presets"
)

// PluginName is the cordis plugin name.
const PluginName = "command-permission"

// usage is the bare-invocation's response shape (dsh /permission
// barecall). It echoes the current preset + the available names so
// the Web PermissionSelect can display a sensible answer when the
// trigger re-opens without arguments (e.g. the legacy command panel).
const usage = "Usage: /permission <preset> (read-only | workspace-write | danger-full-access)"

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"commands", "permission"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		return fmt.Errorf("%s: commands service missing", PluginName)
	}
	// The presets service registers itself under the literal key
	// "permission" (interaction/permission-presets/presets.go:299);
	// no exported ServiceName const exists in that package yet.
	pst, ok := cordis.GetAs[*presets.Service](ctx, "permission")
	if !ok {
		return fmt.Errorf("%s: permission service missing", PluginName)
	}
	// commands.Runtime.Register installs its own fiber effect (see
	// commands/registry.go:80-90), so we don't add an extra disposer
	// here — the registration unloads with the cordis fiber that
	// called apply.
	if _, err := rt.Register(commands.CommandDefinition{
		Name:        "permission",
		Description: "切换权限预设（沙箱模式 + 审批策略）",
		Input: &commands.CommandInputDescriptor{
			Hint: "<preset>",
		},
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			arg := strings.TrimSpace(inv.RawInput)
			if arg == "" {
				// Bare `/permission`: report current preset +
				// the available names (mirrors apiproxy/permission
				// .go:73-83; dsh parity).
				sel, ok := pst.SelectFor(inv.SessionID)
				if !ok {
					return commands.CommandResult{
						Kind: commands.ResultError,
						Text: usage,
					}, nil
				}
				cur, _ := sel["currentValue"].(string)
				return commands.CommandResult{
					Kind: commands.ResultSuccess,
					Text: fmt.Sprintf("current preset %s (available: %s)",
						cur, strings.Join(pst.Names(), ", ")),
				}, nil
			}
			if err := pst.ApplyPreset(inv.SessionID, arg); err != nil {
				return commands.CommandResult{
					Kind: commands.ResultError,
					Text: err.Error(),
				}, nil
			}
			return commands.CommandResult{
				Kind: commands.ResultSuccess,
				Text: "preset " + arg,
			}, nil
		},
	}); err != nil {
		return fmt.Errorf("%s: register /permission: %w", PluginName, err)
	}
	return nil
}

func init() { loader.Register(PluginName, Plugin()) }
