// Package acphost is go-harness as an ACP agent (Agent Client Protocol,
// stdio JSON-RPC): `go-harness acp` serves one ACP client — an editor, or
// the go-tagd daemon's generic "acp" runtime — over stdin/stdout. Each ACP
// session is one harness session: session/new creates it, session/load
// resumes a persisted one, session/prompt runs one turn and streams the
// session's follow events back as session/update, and harness approval
// asks become session/request_permission.
//
// Like the TUI it drives the host only through the
// typert wire contract (tui/client in-process transport); the two seams
// outside the wire are the per-session system prompt (a dynamic
// systemPrompt section) and the client's MCP servers (core/mcp-client
// Mount, tools visible only to the sessions that asked for them).
// See docs/acp.md.
package acphost

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	systemprompt "go-harness/core/system-prompt"
	gateway "go-harness/host/typert/gateway"
	"go-harness/tui/client"
)

func init() { loader.Register(PluginName, Plugin()) }

// PluginName is the cordis.yml entry name.
const PluginName = "acp-server"

// ServiceName is the ctx service the plugin provides (the *Server).
const ServiceName = "acpServer"

// Config is the plugin configuration.
type Config struct {
	// PermissionPreset is applied to every session it opens, new or
	// loaded (/permission <preset>); empty keeps the host default.
	// ACP has no mode switch the client could use, so the config is
	// the only say.
	PermissionPreset string
}

func parseConfig(raw any) Config {
	var c Config
	if m, ok := raw.(map[string]any); ok {
		c.PermissionPreset, _ = m["permissionPreset"].(string)
	}
	return c
}

// Plugin provides the ACP server; `go-harness acp` serves it on stdio.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"typertGateway", "systemPrompt", "tools"},
		Apply: func(ctx *cordis.Context, raw any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("acp-server: typertGateway service not available")
			}
			sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if !ok {
				return fmt.Errorf("acp-server: systemPrompt service not available")
			}
			srv := NewServer(client.NewInProc(g), parseConfig(raw), ctx.Logger())
			srv.mcp = newMCPPool(ctx, srv.log)
			removeSection, err := sp.Section(SectionName, srv.promptFor)
			if err != nil {
				return err
			}
			if _, err := ctx.Provide(ServiceName, srv, nil); err != nil {
				removeSection()
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					srv.Close()
					removeSection()
					return nil
				}, nil
			})
		},
	}
}

// SectionName is the systemPrompt section carrying each session's
// client-supplied system prompt (session/new _meta.systemPrompt).
const SectionName = "acp:client"
