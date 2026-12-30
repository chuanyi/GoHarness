package workflowworker

import (
	"context"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/subagent"
	"go-harness/core/workflow"
)

const serviceName = "workflowEngine"

func init() { loader.Register("workflow-worker", Plugin()) }

// Plugin returns the cordis.Plugin descriptor for the worker engine.
//
// Inject: ["subagents"] (matches dsh WorkerThreadWorkflowEngine.inject
// in workflow-worker-thread/src/index.ts:113). The executor is set
// at Apply time via SetExecutor — we cannot inject the runtime
// directly because that would create a cyclic dependency between
// core/workflow-worker and core/workflow-runtime (the runtime
// references Engine via the executor).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "workflow-worker",
		Inject: []string{"subagents"},
		Apply: func(ctx *cordis.Context, config any) error {
			subs, _ := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			cfg, err := parseConfig(config)
			if err != nil {
				return err
			}
			cfg = ResolveConfig(cfg)
			engine := NewEngine(cfg, subs, nil)
			engine.emits = ctx
			_, err = ctx.Provide(serviceName, engine, nil)
			return err
		},
	}
}

// SetExecutor wires the executor after the workflow-runtime plugin
// has loaded. The runtime package calls this during its Apply.
func SetExecutor(ctx *cordis.Context, exec Executor) bool {
	v, ok := ctx.Get(serviceName)
	if !ok {
		return false
	}
	engine, ok := v.(*Engine)
	if !ok {
		return false
	}
	engine.mu.Lock()
	engine.executor = exec
	engine.mu.Unlock()
	return true
}

// WorkerRun is the holder-owned live workflow run. Implements
// workflow.WorkflowRun.
//
// Lifecycle (mirrors dsh host.ts WorkerRun):
//
//	start → script → settle (one of {Result, Death, Grace}) → dispose
//
// The settlement state machine uses sync.Once as the "exactly once"
// gate, replacing dsh's two-flag (settled + terminalClaimed) dance.
type WorkerRun struct {
	info   workflow.WorkflowRunInfo
	script string
	args   any

	parent          any
	signal          *AbortController
	ctx             context.Context
	maxTotalAgents  int
	maxItemsPerCall int
	// provider is the engine-level subagent provider for the
	// script's agent() calls that omit opts.provider. Resolved at
	// start time from req.SubagentProvider || e.cfg.Provider (the
	// latter resolves to "spawn" via ResolveConfig). See
	// WorkerRun.defaultProvider().
	provider string

	engine *Engine

	// settleReply is the channel that the public Result() Promise
	// reads from. Closed by settleResult after settleResolve fires.
	settleReply chan workflow.WorkflowResult

	// once guards the settle-exactly-once invariant.
	once sync.Once

	// terminalMu guards cancellation, settlement and graceTimer.
	terminalMu      sync.Mutex
	cancelReason    string
	cancelRequested bool
	resultSettled   bool

	// child registry (script-published children + pending starts).
	children *ChildRegistry

	// graceTimer fires after a cancel if the script does not settle
	// within disposeGraceMs. nil until Cancel runs.
	graceTimer *time.Timer
	graceDone  chan struct{}

	// disposed is closed by Dispose() after bounded cleanup.
	disposed    chan struct{}
	disposeOnce sync.Once
	disposeErr  error

	// scriptErr is set when the script body throws (a fatal
	// WorkflowError). drive() reads it after Execute returns.
	scriptErr error

	// disposeFn is the engine-provided disposer for child handles.
	// Set in newWorkerRun.
	disposeFn func(handle any)
}

// newWorkerRun allocates a fresh run handle. caller still owns the
// start trigger; newWorkerRun returns the run with settleReply open.
func newWorkerRun(info workflow.WorkflowRunInfo, req workflow.StartRequest, e *Engine) *WorkerRun {
	parentCtx := context.Background()
	if req.Signal != nil {
		parentCtx = req.Signal
	}
	ctrl := NewAbortController(parentCtx)
	mta := req.MaxTotalAgents
	if mta <= 0 {
		mta = e.cfg.MaxTotalAgents
	}
	wr := &WorkerRun{
		info:            info,
		script:          req.Script,
		args:            req.Args,
		parent:          req.Parent,
		signal:          ctrl,
		ctx:             ctrl.Signal(),
		maxTotalAgents:  mta,
		maxItemsPerCall: e.cfg.MaxItemsPerCall,
		provider:        resolveDefaultProvider(req.SubagentProvider, e.cfg.Provider),
		engine:          e,
		settleReply:     make(chan workflow.WorkflowResult, 1),
		children:        NewChildRegistry(),
		graceDone:       make(chan struct{}),
		disposed:        make(chan struct{}),
	}
	wr.disposeFn = func(handle any) {
		// Default disposer — invoke .Dispose() if available via type
		// assertion. Subagent Run handles from core/subagent have a
		// Dispose() method.
		type disposer interface{ Dispose() error }
		if d, ok := handle.(disposer); ok {
			_ = d.Dispose()
		}
	}
	return wr
}

// ID implements workflow.WorkflowRun.
func (w *WorkerRun) ID() workflow.WorkflowRunId { return w.info.ID }

// defaultProvider returns the engine-level subagent provider that
// the script's agent() calls inherit when they omit opts.provider.
// Resolved at newWorkerRun time; safe to read without locking.
func (w *WorkerRun) defaultProvider() string { return w.provider }

// resolveDefaultProvider picks the effective default provider for a
// run: per-request override first, then the engine config (which
// ResolveConfig already normalized to "spawn" when unset).
func resolveDefaultProvider(reqProvider, cfgProvider string) string {
	if reqProvider != "" {
		return reqProvider
	}
	return cfgProvider
}

// Meta implements workflow.WorkflowRun.
func (w *WorkerRun) Meta() workflow.WorkflowMeta { return w.info.Meta }

// Result implements workflow.WorkflowRun. Blocks until settle.
func (w *WorkerRun) Result() workflow.WorkflowResult {
	return <-w.settleReply
}

// Cancel implements workflow.WorkflowRun. Idempotent; first reason wins.
func (w *WorkerRun) Cancel(reason string) {
	w.terminalMu.Lock()
	if w.cancelRequested {
		w.terminalMu.Unlock()
		return
	}
	w.cancelRequested = true
	if w.cancelReason == "" {
		w.cancelReason = reason
	}
	w.terminalMu.Unlock()
	// Cancel the abort controller so in-flight children observe it.
	w.signal.Abort()
	// Arm the grace timer (if not already settled).
	w.armGraceTimer()
}

// Dispose implements workflow.WorkflowRun. Idempotent.
func (w *WorkerRun) Dispose() error {
	w.disposeOnce.Do(func() {
		w.detachInputSignal()
		w.Cancel("workflow disposed")
		// First reap pass.
		w.reapChildren("workflow disposed")
		// Wait for settlement OR grace expiry.
		select {
		case <-w.settled():
		case <-time.After(time.Duration(w.engine.cfg.DisposeGraceMs) * time.Millisecond):
			w.engine.fireGraceSettle(w)
		}
		// Wait for child quiescence OR grace.
		select {
		case <-w.childQuiescence():
		case <-time.After(time.Duration(w.engine.cfg.DisposeGraceMs) * time.Millisecond):
		}
		// Second reap pass (matches dsh host.ts:239/248 — survivors
		// that became quiescence-ready during dispose).
		w.reapChildren("workflow disposed (post-quiescence)")
		close(w.disposed)
	})
	<-w.disposed
	return w.disposeErr
}

// settled returns a channel closed when the run settles.
func (w *WorkerRun) settled() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-w.settleReply
		close(ch)
	}()
	return ch
}

// childQuiescence returns a channel closed when all children are
// disposed (no pending starts, no active entries).
func (w *WorkerRun) childQuiescence() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		for {
			if w.children.Started() == 0 || len(w.children.Active()) == 0 {
				close(ch)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return ch
}

// reapChildren calls Dispose on every tracked child. Idempotent.
func (w *WorkerRun) reapChildren(_ string) {
	w.children.DisposeAll(w.disposeFn)
}

// detachInputSignal removes the link to the caller's signal (best-effort).
func (w *WorkerRun) detachInputSignal() {
	// No-op for now: the input signal owns a context that the abort
	// controller derived from; we don't currently hold an explicit
	// unsubscribe handle.
}

// armGraceTimer arms the grace timer if not already running.
func (w *WorkerRun) armGraceTimer() {
	w.terminalMu.Lock()
	defer w.terminalMu.Unlock()
	if w.resultSettled || w.graceTimer != nil {
		return
	}
	delay := time.Duration(w.engine.cfg.DisposeGraceMs) * time.Millisecond
	w.graceTimer = time.AfterFunc(delay, func() {
		w.engine.fireGraceSettle(w)
	})
}

// settleResult resolves the run's public promise with r. Idempotent.
func (w *WorkerRun) settleResult(r workflow.WorkflowResult, _ error) {
	w.once.Do(func() {
		w.terminalMu.Lock()
		w.cancelReason = ""
		w.resultSettled = true
		timer := w.graceTimer
		w.graceTimer = nil
		w.terminalMu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		w.detachInputSignal()
		w.settleReply <- r
		close(w.settleReply)
	})
}

// eventSink returns the engine-side EventSink bound to this run.
func (w *WorkerRun) eventSink() EventSink {
	return w.engine.eventSinkFor(w.info)
}
