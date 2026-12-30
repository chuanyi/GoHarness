package goalrounddriver

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// Plugin is the cordis plugin entry point for the goal-round-driver
// (dsh @deepseek-ai/dsh-goal-round-driver).
//
// Phase 3b-γ-2 lands the full event loop: 8+ listeners, drive()
// worker, requestDrive coalescing, and agent.Followup enqueue with
// Source.Metadata round attribution.
func init() { loader.Register("goal-round-driver", Plugin()) }

func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "goal-round-driver",
		Inject: []string{"agents", "goalRuntime", "sessionProjections", "sessions"},
		Apply: func(ctx *cordis.Context, _ any) error {
			states := NewStateMap()
			rt, _ := cordis.GetAs[*goal.Runtime](ctx, "goalRuntime")
			reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			proj, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, "sessionProjections")
			store, _ := cordis.GetAs[*session.Store](ctx, "sessions")

			driver := NewDriver(ctx, states, rt, proj, reg, store)
			registerListeners(driver, ctx)

			// On plugin load, disarm every live agent's goal — the
			// driver never inherits hidden automatic authority from
			// an earlier producer instance (dsh load semantics).
			if reg != nil {
				for _, a := range reg.List() {
					st := states.GetOrCreate(a.Session().ID(), a)
					driver.disarm(st)
				}
			}

			_, err := ctx.Provide(ServiceName, &Service{states: states}, nil)
			return err
		},
	}
}

// ServiceName is the canonical cordis service name the driver
// publishes for cross-plugin read access (Phase 3b-δ's tool layer
// will consult it to know whether automatic continuation is active).
const ServiceName = "goalRoundDriver"

// Service is the small public surface the driver exposes. Phase 3b-γ-2
// ships the StateMap reader; γ-3 will add IsDriverActive(agent).
type Service struct {
	states *StateMap
}

// States returns the per-agent state cache (read-only access for
// tools + tests).
func (s *Service) States() *StateMap { return s.states }
