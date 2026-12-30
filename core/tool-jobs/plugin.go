package tool_jobs

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/core/system-prompt"
	"go-harness/llm/llm"
)

// Plugin mounts tool-jobs: attaches the controller, registers the
// three tools, the system-prompt section, and the wakeup listener.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"tools", "jobs"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, cfg any) error {
	conf := resolveConfig(cfg)
	if err := validateConfig(conf); err != nil {
		return err
	}
	reg, ok := cordis.GetAs[jobs.JobRegistry](ctx, jobs.ServiceName)
	if !ok {
		return fmt.Errorf("tool-jobs: jobs service missing (cordis.yml must list jobs-local before tool-jobs)")
	}
	t := &ToolJobs{
		ctx:                 ctx,
		jobs:                reg,
		waitTimeoutMs:       conf.WaitTimeoutMs,
		maxWaitTimeoutMs:    conf.MaxWaitTimeoutMs,
		completionDelivery:  conf.CompletionDelivery,
		maxConsecutiveWakes: conf.MaxConsecutiveWakes,
		spentWakes:          map[string]int{},
		killedByModel:       map[jobs.JobID]bool{},
	}
	// 1. Attach the controller so Start calls succeed.
	ctrlDispose := reg.AttachController(LoaderName)
	// 2. Register the three tools.
	if err := t.registerTools(); err != nil {
		ctrlDispose()
		return err
	}
	// 3. Listen for settlements.
	dispose := reg.OnJobDone(func(snap jobs.JobSnapshot, owner jobs.AgentRef) {
		t.onJobDone(snap, owner)
	})
	// Refill a capped wake budget whenever human input enters a step
	// (dsh agent/inbox/claimed with a user source).
	if t.completionDelivery == CompletionWakeup && t.maxConsecutiveWakes > 0 {
		_, _ = cordis.OnWithOptions(ctx, agent.AgentInboxClaimed, cordis.ListenerOptions{Global: true},
			func(p agent.InboxClaimedPayload) {
				for _, m := range p.Messages {
					if m.Source.Kind == llm.SourceUser {
						t.mu.Lock()
						delete(t.spentWakes, p.AgentID)
						t.mu.Unlock()
						return
					}
				}
			})
	}
	// Cross-call guidance (dsh tool:jobs section).
	if sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt"); ok {
		if disposeSection, err := sp.Section("tool:jobs", jobsGuidance); err == nil {
			_ = ctx.Effect(func() (func() error, error) {
				return func() error { disposeSection(); return nil }, nil
			})
		}
	}
	// 4. Bind disposal to the plugin fiber.
	_ = ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			ctrlDispose()
			return nil
		}, nil
	})
	if _, err := ctx.Provide(ServiceName, t, nil); err != nil {
		return err
	}
	return nil
}

func init() { loader.Register(LoaderName, Plugin()) }

// ServiceName is the cordis service key. tool-jobs publishes its
// apply-side helpers so session-controller (Phase D) and future
// consumers can read the listener-broadcast state without going
// through the tools runtime.
const ServiceName = "toolJobs"

// resolveConfig decodes the loader config map; defaults applied.
func resolveConfig(cfg any) Config {
	c := Config{
		WaitTimeoutMs:       DefaultWaitTimeoutMs,
		MaxWaitTimeoutMs:    DefaultMaxWaitTimeoutMs,
		CompletionDelivery:  CompletionWakeup,
		MaxConsecutiveWakes: DefaultMaxConsecutiveWakes,
	}
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := m["waitTimeoutMs"].(int64); ok && v > 0 {
			c.WaitTimeoutMs = v
		} else if v, ok := m["waitTimeoutMs"].(int); ok && v > 0 {
			c.WaitTimeoutMs = int64(v)
		}
		if v, ok := m["maxWaitTimeoutMs"].(int64); ok && v > 0 {
			c.MaxWaitTimeoutMs = v
		} else if v, ok := m["maxWaitTimeoutMs"].(int); ok && v > 0 {
			c.MaxWaitTimeoutMs = int64(v)
		}
		if v, ok := m["maxConsecutiveWakes"].(int); ok && v >= 0 {
			c.MaxConsecutiveWakes = v
		} else if v, ok := m["maxConsecutiveWakes"].(int64); ok && v >= 0 {
			c.MaxConsecutiveWakes = int(v)
		}
		if v, ok := m["completionDelivery"].(string); ok && v != "" {
			c.CompletionDelivery = CompletionDelivery(v)
		}
	}
	return c
}

func validateConfig(c Config) error {
	if c.WaitTimeoutMs <= 0 {
		return fmt.Errorf("tool-jobs: waitTimeoutMs must be > 0")
	}
	if c.MaxWaitTimeoutMs <= 0 {
		return fmt.Errorf("tool-jobs: maxWaitTimeoutMs must be > 0")
	}
	if c.WaitTimeoutMs > c.MaxWaitTimeoutMs {
		return fmt.Errorf("tool-jobs: waitTimeoutMs (%d) > maxWaitTimeoutMs (%d)",
			c.WaitTimeoutMs, c.MaxWaitTimeoutMs)
	}
	return nil
}

// ToolJobs is the apply-time service handle. Today it owns the
// wakeup-budget bookkeeping and the system-prompt section text.
// Phase D will read ServiceName from the session-controller; the
// shape is fixed here.
type ToolJobs struct {
	ctx                 *cordis.Context
	jobs                jobs.JobRegistry
	waitTimeoutMs       int64
	maxWaitTimeoutMs    int64
	completionDelivery  CompletionDelivery
	maxConsecutiveWakes int

	mu         sync.Mutex
	spentWakes map[string]int
	// killedByModel holds live jobs whose kill the model requested via
	// job_kill: that tool result is its delivery, so the settlement
	// notice is skipped.
	killedByModel map[jobs.JobID]bool
}

// jobsGuidance is the dsh tool:jobs system-prompt section.
const jobsGuidance = "Track every background job id you start. You are notified in-session when a job finishes — do not busy-poll or sleep on one; keep working on independent steps and do not duplicate a running job's work. Before giving a final answer, collect every still-relevant job with job_output (set wait: true only when you are genuinely blocked on it), and job_kill jobs that stopped mattering."

// Compile-time guard: an absent jobs service must not silently let
// the plugin mount. The apply() error path handles it.
var _ = errors.New
var _ context.Context
