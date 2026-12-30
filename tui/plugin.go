// Package tuihost is the go-harness terminal UI: one cordis plugin ("tui")
// that exposes a Host service; `go-harness tui` boots cordis.tui.yml and
// calls Host.Run on the main goroutine.
//
// The TUI talks to the host exclusively through the typert wire contract
// (tui/client, in-process transport) — the same RPC methods, streams and
// $events the Web front-end uses — and renders with go-tui (tui/view).
// See docs/tui.md.
package tuihost

import (
	"fmt"
	"os"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
	"go-harness/tui/client"
)

func init() { loader.Register("tui", Plugin()) }

// ServiceName is the ctx service the plugin provides.
const ServiceName = "tui"

// Host owns the transport the terminal UI runs over.
type Host struct {
	transport client.Transport
}

// Transport exposes the host transport (tests drive it directly).
func (h *Host) Transport() client.Transport { return h.transport }

// Plugin provides the "tui" service over the typert gateway.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tui",
		Inject: []string{"typertGateway"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("tui: typertGateway service not available")
			}
			_, err := ctx.Provide(ServiceName, &Host{transport: client.NewLocal(g, ctx)}, nil)
			return err
		},
	}
}

// RunOptions configures one TUI run.
type RunOptions struct {
	// ResumeID attaches to an existing session.
	ResumeID string
	// Continue attaches to the most recent session in Cwd.
	Continue bool
	// Cwd is the working directory for new sessions (default: process cwd).
	Cwd string
}

// cwdOr returns dir, or the process working directory when empty.
func cwdOr(dir string) string {
	if dir != "" {
		return dir
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

// Attach builds a Host over a running `go-harness serve` (WS transport):
// the TUI then drives that process's sessions instead of booting its own
// plugin tree. close releases the connection.
func Attach(addr string) (host *Host, close func(), err error) {
	ws, err := client.DialWS(addr)
	if err != nil {
		return nil, nil, err
	}
	return &Host{transport: ws}, ws.Close, nil
}
