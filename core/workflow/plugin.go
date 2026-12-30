package workflow

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"
)

// ServiceName is the canonical cordis service name the workflow seam
// publishes for cross-plugin read access. Model-facing tools
// (interaction/tool-workflow, interaction/tool-ralph) inject this.
const ServiceName = "workflowEngine"

// PluginPlaceholder is the seam-side stub plugin. The real engine
// implementation lives in core/workflow-worker/ and provides itself
// under the same ServiceName. This file just guarantees the seam is
// registered as a load-time plugin (so downstream Inject: ["workflowEngine"]
// resolves at boot even if the worker plugin is later added).
//
// In production, core/workflow-worker is mounted AFTER this and
// re-Provides the same name (the second Provide replaces the stub),
// matching the dsh pattern where the seam package and the engine
// package are separate concerns.
func init() { loader.Register("workflow", Plugin()) }

// Plugin returns the cordis.Plugin descriptor for the seam. The seam
// itself publishes no service (EngineConfig + types only); the
// worker plugin in core/workflow-worker is what provides
// "workflowEngine" at boot.
//
// We register as "workflow-seam" (the loader id) but provide no
// service name. This is intentional — the seam is purely declarative.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "workflow-seam",
		Inject: nil,
		Apply: func(ctx *cordis.Context, _ any) error {
			// Validate the closed union + code taxonomy is intact at boot.
			// (Cheap; runs once. Defends against accidental enum drift.)
			if len(AllCodes) != 11 {
				return fmt.Errorf("workflow-seam: code taxonomy drift (got %d codes, want 11)", len(AllCodes))
			}
			if len(AllEventNames) != 6 {
				return fmt.Errorf("workflow-seam: event taxonomy drift (got %d events, want 6)", len(AllEventNames))
			}
			return nil
		},
	}
}
