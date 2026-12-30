package workflowsubagentbridge

import (
	"gocordis/cordis"
	"gocordis/loader"
)

// init registers the package's plugin descriptor under the
// loader name "workflow-subagent-bridge". This package currently
// hosts only the Bridge type (used by core/workflow-runtime's
// plugin via direct import), so the registered Plugin is a no-op
// placeholder that satisfies cordis.yml's entry requirement. A
// future refactor that surfaces Bridge as a service can give the
// placeholder real Apply work.
func init() { loader.Register("workflow-subagent-bridge", Plugin()) }

// Plugin returns the placeholder descriptor. The cordis.yml entry
// `name: workflow-subagent-bridge` resolves through this — the
// actual seam wiring happens in core/workflow-runtime which
// directly imports this package for the Bridge type.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "workflow-subagent-bridge",
		Apply: func(_ *cordis.Context, _ any) error {
			return nil
		},
	}
}
