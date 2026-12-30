package terminalcontroller

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	persistence "go-harness/core/session-persistence"

	localsub "go-harness/host/subprocess/local"
	gateway "go-harness/host/typert/gateway"
)

func init() { loader.Register("terminal-controller", Plugin()) }

// Plugin mounts the browser-facing terminal Remote API.
//
// dsh wires the same surface under namespace `terminal`; go-harness
// uses the same wire names so the existing ui-sidebar-terminal FE
// (already rsynced from deepseek-harness) lights up without a frontend
// patch.
//
// Inject dependencies:
//   - typertGateway    — wire dispatch
//   - agents           — resolve session → live agent
//   - subprocess-local — spawn PTY (localsub.Runtime.SpawnTerminal)
//
// The controller does NOT inject the core/terminal.TerminalSessionService:
// the dsh controller owns its own browser-facing state map, and the
// model-facing PTY registry is a separate concern (terminal_open /
// terminal_send / terminal_read / terminal_signal / terminal_close /
// terminal_list tools). The two coexist but do not share records.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "terminal-controller",
		Inject: []string{
			"typertGateway",
			"agents",
			"subprocess",
			"sessionPersistence",
		},
		Apply: func(ctx *cordis.Context, _ any) error {
			gw, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("terminal-controller: typertGateway service missing")
			}
			agents, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			if !ok {
				return fmt.Errorf("terminal-controller: agents service missing")
			}
			sub, ok := cordis.GetAs[*localsub.Runtime](ctx, "subprocess")
			if !ok {
				return fmt.Errorf("terminal-controller: subprocess service missing")
			}
			pst, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
			if !ok {
				return fmt.Errorf("terminal-controller: sessionPersistence service missing")
			}
			c := newController(ctx, gw, agents, sub, pst)
			c.registerMethods()
			c.registerStreams()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}
