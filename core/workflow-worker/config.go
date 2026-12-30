// Package workflow-worker is the Go port of
// packages/workflow/workflow-worker-thread/{host,index,session,worker}.ts.
//
// It provides:
//   - WorkerRun: holder-owned live workflow run with the settlement
//     state machine (sync.Once "exactly once" gate, grace timer,
//     child registry, dispose idempotency).
//   - Engine: the cordis service implementing workflow.Engine.
//   - config / child registry helpers.
//
// This package does NOT import goja — script execution lives in
// core/workflow-runtime. The engine delegates script execution to
// a runtime.Executor (set via Engine.Executor in Apply).
package workflowworker

import (
	"fmt"
	"runtime"
)

// Config is the deployment-time engine configuration. Defaults
// mirror dsh packages/workflow/workflow-worker-thread/src/index.ts:32-49.
type Config struct {
	// Provider is the ctx.subagents provider children run on
	// (default "spawn").
	Provider string
	// MaxConcurrentAgents caps concurrent agent() calls. 0 means
	// auto: min(16, max(1, cores-2)). dsh default.
	MaxConcurrentAgents int
	// MaxTotalAgents is the runaway-loop backstop — total agent()
	// calls one run may start. Default 1000. dsh default.
	MaxTotalAgents int
	// MaxItemsPerCall is the items accepted by a single
	// parallel()/pipeline() call. Default 4096. dsh default.
	MaxItemsPerCall int
	// SyncTimeoutMs is the vm timeout for the script's initial
	// synchronous slice. Default 5000. dsh default.
	SyncTimeoutMs int
	// DisposeGraceMs is how long after cancellation an unsettled
	// script may keep running before the run force-settles "canceled"
	// and the worker is terminated. Default 5000. dsh default.
	DisposeGraceMs int
}

// ResolveConfig applies defaults + clamps invalid values.
func ResolveConfig(c Config) Config {
	if c.Provider == "" {
		c.Provider = "spawn"
	}
	if c.MaxConcurrentAgents <= 0 {
		// dsh auto: min(16, max(1, availableParallelism() - 2)).
		c.MaxConcurrentAgents = min(16, max(1, runtime.NumCPU()-2))
	}
	if c.MaxTotalAgents <= 0 {
		c.MaxTotalAgents = 1000
	}
	if c.MaxItemsPerCall <= 0 {
		c.MaxItemsPerCall = 4096
	}
	if c.SyncTimeoutMs <= 0 {
		c.SyncTimeoutMs = 5000
	}
	if c.DisposeGraceMs <= 0 {
		c.DisposeGraceMs = 5000
	}
	return c
}

// parseConfig decodes the plugin config (dsh WorkerThreadWorkflowEngine
// Config schema: provider, maxConcurrentAgents, maxTotalAgents,
// maxItemsPerCall, syncTimeoutMs, disposeGraceMs). Absent keys keep
// their defaults; a wrong type or a negative number fails loud.
func parseConfig(raw any) (Config, error) {
	var c Config
	if raw == nil {
		return c, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return c, fmt.Errorf("workflow-worker: config must be an object, got %T", raw)
	}
	if v, ok := m["provider"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return c, fmt.Errorf("workflow-worker: provider must be a string")
		}
		c.Provider = s
	}
	for key, dst := range map[string]*int{
		"maxConcurrentAgents": &c.MaxConcurrentAgents,
		"maxTotalAgents":      &c.MaxTotalAgents,
		"maxItemsPerCall":     &c.MaxItemsPerCall,
		"syncTimeoutMs":       &c.SyncTimeoutMs,
		"disposeGraceMs":      &c.DisposeGraceMs,
	} {
		v, ok := m[key]
		if !ok {
			continue
		}
		var n int
		switch x := v.(type) {
		case int:
			n = x
		case int64:
			n = int(x)
		case float64:
			n = int(x)
			if float64(n) != x {
				return c, fmt.Errorf("workflow-worker: %s must be an integer", key)
			}
		default:
			return c, fmt.Errorf("workflow-worker: %s must be a number", key)
		}
		if n < 0 {
			return c, fmt.Errorf("workflow-worker: %s must be >= 0", key)
		}
		*dst = n
	}
	return c, nil
}
