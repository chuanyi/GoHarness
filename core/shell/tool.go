package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/jobs"
	"go-harness/core/sandbox"
	"go-harness/core/sandbox-policy"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// ToolSpec configures one model-facing shell tool (dsh tool-bash /
// tool-pwsh over one ShellExecutor).
type ToolSpec struct {
	// Name is the tool name ("bash" / "pwsh").
	Name string
	// Description is the model-facing tool description.
	Description string
	// Exec is the executor bundle (runtime + shell + default cwd).
	Exec ShellExec
	// Policy is the optional sandbox policy seam.
	Policy *sandboxpolicy.Policy
	// CommandPrefix is prepended to the command before spawn (the
	// UTF-8 console prefix); the job label and card keep the original.
	CommandPrefix string
	// DshEnv collects the trusted DSH_* overlay for one call (dsh
	// shellEnv.collect); nil sends none.
	DshEnv func(rc tools.RunContext) map[string]string
	// EnableRunInBackground exposes run_in_background (dsh default true).
	EnableRunInBackground bool
	// PromoteOnTimeout keeps a foreground command that reaches its
	// timeout running as a background job instead of killing it (dsh
	// default true); applies only while background execution is on.
	PromoteOnTimeout bool
	// Section is the tool's system-prompt guidance (name, text); empty
	// name skips it.
	SectionName, SectionText string
}

// shellCall is the parsed tool arguments (dsh BashToolArgs).
type shellCall struct {
	Command         string `json:"command"`
	Description     string `json:"description"`
	TimeoutMs       int64  `json:"timeoutMs"`
	Workdir         string `json:"workdir"`
	RunInBackground bool   `json:"run_in_background"`
	// SandboxPermissions / Justification are the escalation pair (nil =
	// absent).
	SandboxPermissions *string `json:"-"`
	Justification      *string `json:"-"`
	// grantedMode is the sandbox mode this one call runs under once an
	// escalation is resolved ("" = the standing mode).
	grantedMode string
}

// RegisterShellTool registers one shell tool on the tools runtime,
// scoped to the plugin fiber. Every call registers its process with the
// jobs registry as it starts when one is composed: run_in_background
// returns the id at once, and a foreground call waits on its job until
// the command finishes or the timeout passes, at which point it returns
// the same id (dsh tool-bash 0.1.7). Without a registry (or when it
// refuses the job) the command runs under the executor's deadline kill.
func RegisterShellTool(ctx *cordis.Context, spec ToolSpec) error {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("%s: tools service missing", spec.Name)
	}
	t := &shellTool{ctx: ctx, spec: spec}
	dispose, err := toolls.Register(t.definition())
	if err != nil {
		return err
	}
	if spec.SectionName != "" {
		type sectioner interface {
			Section(name string, text any) (func(), error)
		}
		if sp, ok := cordis.GetAs[sectioner](ctx, "systemPrompt"); ok {
			if d, err := sp.Section(spec.SectionName, spec.SectionText); err == nil {
				_ = ctx.Effect(func() (func() error, error) { return func() error { d(); return nil }, nil })
			}
		}
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
}

type shellTool struct {
	ctx  *cordis.Context
	spec ToolSpec
}

func (t *shellTool) runtime() *LocalRuntime {
	lr, _ := t.spec.Exec.Runtime.(*LocalRuntime)
	return lr
}

func (t *shellTool) promote() bool {
	return t.spec.EnableRunInBackground && t.spec.PromoteOnTimeout
}

func (t *shellTool) definition() *tools.ToolDefinition {
	timeoutDesc := "Timeout in milliseconds. The executor applies its configured default and cap, and kills the command on expiry."
	if t.promote() {
		timeoutDesc = "Timeout in milliseconds. The executor applies its configured default and cap; on expiry the command moves to the background as a job instead of being killed."
	}
	props := map[string]any{
		"command": map[string]any{"type": "string", "description": "The " + t.spec.Name + " command to execute."},
		"description": map[string]any{"type": "string", "description": "Clear, concise description of what this command does in active voice, " +
			"5-10 words (shown in the UI). Examples: \"ls\" → \"List files in current directory\"; " +
			"\"git status\" → \"Show working tree status\"; \"npm install\" → \"Install package dependencies\"."},
		"timeoutMs": map[string]any{"type": "number", "description": timeoutDesc},
		"workdir":   map[string]any{"type": "string", "description": "Working directory for this command. Defaults to the session workspace; a relative path is resolved against it."},
	}
	if t.spec.Policy != nil {
		// A confining executor advertises the escalation pair (dsh
		// tool-bash escalationModes).
		enum := make([]any, 0, len(sandbox.EscalationTargets))
		for _, m := range sandbox.EscalationTargets {
			enum = append(enum, m)
		}
		props["sandbox_permissions"] = map[string]any{"type": "string", "enum": enum, "description": sandbox.PermissionsDescription("command")}
		props["justification"] = map[string]any{"type": "string", "description": "Required with sandbox_permissions: one sentence for the user explaining why this exact command needs the wider access. " +
			"Use the language of the user’s current request."}
	}
	if t.spec.EnableRunInBackground {
		props["run_in_background"] = map[string]any{"type": "boolean", "description": "Run in the background and return a job id immediately (collect with job_output, stop with job_kill). No timeout applies."}
	}
	schema, _ := json.Marshal(map[string]any{
		"type":       "object",
		"properties": props,
		"required":   []string{"command", "description"},
	})
	return &tools.ToolDefinition{
		Name:             t.spec.Name,
		Description:      t.spec.Description,
		Parameters:       losslessjson.MustUnmarshal(schema),
		ConcurrencySafe:  false,
		RequiresApproval: true,
		Execute:          t.execute,
		Render:           t.render,
	}
}

func parseCall(args losslessjson.Value) shellCall {
	var c shellCall
	m, _ := args.(map[string]any)
	c.Command, _ = m["command"].(string)
	c.Description, _ = m["description"].(string)
	c.Workdir, _ = m["workdir"].(string)
	c.RunInBackground, _ = m["run_in_background"].(bool)
	if v, ok := m["sandbox_permissions"].(string); ok {
		c.SandboxPermissions = &v
	}
	if v, ok := m["justification"].(string); ok {
		c.Justification = &v
	}
	switch v := m["timeoutMs"].(type) {
	case int:
		c.TimeoutMs = int64(v)
	case int64:
		c.TimeoutMs = v
	case float64:
		c.TimeoutMs = int64(v)
	case json.Number:
		n, _ := v.Int64()
		c.TimeoutMs = n
	}
	return c
}

// preparedCall is one resolved execution (dsh ShellExecSpec).
type preparedCall struct {
	argv    []string
	opts    RunOptions
	timeout time.Duration
}

func (t *shellTool) prepare(call shellCall, rc tools.RunContext) (preparedCall, error) {
	if strings.TrimSpace(call.Command) == "" {
		return preparedCall{}, fmt.Errorf("%s: 命令为空", t.spec.Name)
	}
	if m, ok := argTimeout(call); ok && m <= 0 {
		return preparedCall{}, fmt.Errorf("invalid timeoutMs: expected a positive number, got %d", m)
	}
	mode := sandboxpolicy.ModeDangerFullAccess
	if t.spec.Policy != nil {
		mode = t.spec.Policy.ModeFor(rc.AgentID)
		if call.grantedMode != "" {
			mode = call.grantedMode
		}
		if !sandboxpolicy.AllowedCommand(mode) {
			// Go refuses commands under read-only (no read-only runner);
			// the refusal reads as the shared denial + escalation hint.
			return preparedCall{}, fmt.Errorf("%s\n%s", sandbox.DenialMarker(mode), sandbox.EscalationHintMarker("command"))
		}
	}
	lr := t.runtime()
	base := t.spec.Exec.Cwd
	if lr != nil {
		base = lr.Effective().Cwd
	}
	if rc.Session != nil {
		if cwd := rc.Session.Header().Cwd; cwd != "" {
			base = cwd
		}
	}
	cwd := CanonicalWorkdir(call.Workdir, base)
	argv := t.spec.Exec.Shell.Argv(t.spec.CommandPrefix + call.Command)
	if mode != sandboxpolicy.ModeDangerFullAccess {
		if t.spec.Policy == nil {
			return preparedCall{}, &sandbox.UnavailableError{Mode: mode}
		}
		resp, err := t.spec.Policy.Confine(sandbox.ConfineRequest{Argv: argv, Mode: mode, Workspace: cwd})
		if err != nil {
			return preparedCall{}, err
		}
		argv = resp.Wrapped
	}
	timeout := time.Duration(call.TimeoutMs) * time.Millisecond
	if lr != nil {
		timeout = lr.ResolveTimeout(call.TimeoutMs)
	} else if timeout <= 0 {
		timeout = DefaultTimeout
	}
	opts := RunOptions{Cwd: cwd, Timeout: timeout}
	if t.spec.DshEnv != nil {
		opts.DshEnv = t.spec.DshEnv(rc)
	}
	return preparedCall{argv: argv, opts: opts, timeout: timeout}, nil
}

// resolveEscalation validates the escalation pair (dsh validateBashArgs)
// and resolves a strictly wider request through the approval channel
// before anything runs; the grant applies to this one call.
func (t *shellTool) resolveEscalation(ctx context.Context, call *shellCall, rc tools.RunContext) error {
	standing := ""
	if t.spec.Policy != nil {
		standing = t.spec.Policy.ModeFor(rc.AgentID)
	}
	perm, why := call.SandboxPermissions, call.Justification
	// Repeating the standing mode is a no-op, justification or not.
	if perm != nil && *perm == standing {
		return nil
	}
	if perm == nil && why != nil && strings.TrimSpace(*why) == "" {
		why = nil
	}
	if err := sandbox.ValidateEscalationArgs(perm, why); err != nil {
		return err
	}
	if perm == nil {
		return nil
	}
	if t.spec.Policy == nil {
		return fmt.Errorf("sandbox_permissions is not available in this composition (no sandboxing executor to escalate)")
	}
	asker, _ := cordis.GetAs[sandbox.EscalationAsker](t.ctx, "approval")
	granted, err := sandbox.ApproveEscalation(
		sandbox.EscalationRequest{RequestedMode: *perm, Justification: *why, EffectiveMode: standing, Subject: "command"},
		sandbox.EscalationApproval{Approver: sandbox.ApproverOf(asker), AgentID: rc.AgentID, CallID: rc.CallID, ToolName: t.spec.Name, Signal: ctx},
	)
	if err != nil {
		return err
	}
	call.grantedMode = granted
	return nil
}

func argTimeout(c shellCall) (int64, bool) {
	return c.TimeoutMs, c.TimeoutMs != 0
}

func (t *shellTool) jobs() jobs.JobRegistry {
	reg, ok := cordis.GetAs[jobs.JobRegistry](t.ctx, jobs.ServiceName)
	if !ok {
		return nil
	}
	return reg
}

func (t *shellTool) execute(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	call := parseCall(args)
	if err := t.resolveEscalation(ctx, &call, rc); err != nil {
		return nil, err
	}
	prep, err := t.prepare(call, rc)
	if err != nil {
		return nil, err
	}
	lr := t.runtime()
	if lr == nil {
		return nil, fmt.Errorf("%s: executor does not support process handles", t.spec.Name)
	}
	registry := t.jobs()
	if call.RunInBackground {
		if !t.spec.EnableRunInBackground {
			return nil, fmt.Errorf("run_in_background is disabled for this deployment (enableRunInBackground: false)")
		}
		if registry == nil {
			return nil, fmt.Errorf("background jobs unavailable: load @deepseek-ai/dsh-jobs and @deepseek-ai/dsh-tool-jobs")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		opts := prep.opts
		opts.NoDeadline = true
		opts.Timeout = 0
		started, err := t.startJob(registry, lr, call, rc, prep.argv, opts)
		if err != nil {
			return nil, err
		}
		return toValue(map[string]any{"kind": "background", "jobId": string(started.id)}), nil
	}
	// A foreground call is a job the tool waits on, so the command is
	// visible and killable from the moment it starts and outlives the
	// wait when the timeout passes. Admission refused at the start runs
	// the command under the deadline kill instead.
	if registry != nil && t.promote() {
		opts := prep.opts
		opts.NoDeadline = true
		opts.Timeout = 0
		started, err := t.startJob(registry, lr, call, rc, prep.argv, opts)
		if err == nil {
			return t.waitOnJob(ctx, registry, started, rc, prep.timeout)
		}
		if t.ctx != nil {
			t.ctx.Logger().Warn(t.spec.Name+": job registration refused, running in the foreground with the timeout kill instead", "error", err)
		}
	}
	proc, err := lr.Start(ctx, prep.argv, prep.opts)
	if err != nil {
		return nil, err
	}
	res, err := proc.Result()
	if err != nil {
		return nil, err
	}
	if res.Aborted {
		return nil, context.Canceled
	}
	return foregroundValue(res, ""), nil
}

// startedJob is one registered command: its id, the process once the
// starter spawned it, and the reason an outside kill gave.
type startedJob struct {
	foreground *jobs.ForegroundClaim
	id         jobs.JobID
	owner      jobs.AgentRef

	mu      sync.Mutex
	proc    *Process
	stopped string
}

func (s *startedJob) process() *Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc
}

func (s *startedJob) stoppedReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

type ownerRef string

func (o ownerRef) ID() string { return string(o) }

// startJob registers the command as a job; the process spawns inside
// the starter, after admission (dsh processJob).
func (t *shellTool) startJob(registry jobs.JobRegistry, lr *LocalRuntime, call shellCall, rc tools.RunContext, argv []string, opts RunOptions) (*startedJob, error) {
	started := &startedJob{}
	if !call.RunInBackground {
		started.foreground = new(jobs.ForegroundClaim)
	}
	var owner jobs.AgentRef
	if rc.AgentID != "" {
		owner = ownerRef(rc.AgentID)
	}
	started.owner = owner
	source := func(channel string) jobs.JobOutputSource {
		return jobs.JobOutputSource{Channel: channel, Read: func(from int64) jobs.SourceRead {
			p := started.process()
			if p == nil {
				return jobs.SourceRead{Next: from}
			}
			c := p.Stdout()
			if channel == jobs.ChannelStderr {
				c = p.Stderr()
			}
			r := c.ReadFrom(from)
			return jobs.SourceRead{Text: r.Text, Next: r.Next, Lossy: r.Lossy, SpillPath: r.SpillPath}
		}}
	}
	id, err := registry.Start(jobs.JobStart{
		Foreground: started.foreground,
		Kind:       jobs.JobKindBash,
		Label:      call.Command,
		Owner:      owner,
		Output:     []jobs.JobOutputSource{source(jobs.ChannelStdout), source(jobs.ChannelStderr)},
		Run: func(jobs.JobHandle) jobs.JobHooks {
			jobCtx, cancel := context.WithCancel(context.Background())
			done := make(chan jobs.JobOutcome, 1)
			var once sync.Once
			go func() {
				p, err := lr.Start(jobCtx, argv, opts)
				if err != nil {
					status := jobs.JobStatusFailed
					if jobCtx.Err() != nil {
						status = jobs.JobStatusKilled
					}
					done <- jobs.JobOutcome{Status: status, Detail: err.Error()}
					return
				}
				started.mu.Lock()
				started.proc = p
				started.mu.Unlock()
				if jobCtx.Err() != nil {
					p.Kill()
				}
				<-p.Done()
				done <- processOutcome(p)
			}()
			return jobs.JobHooks{
				Done: done,
				// A kill from outside this call (the human's, a parallel
				// job_kill) reaches the process here; its reason is what
				// the model reads.
				Cancel: func(reason string) {
					once.Do(func() {
						started.mu.Lock()
						started.stopped = reason
						p := started.proc
						started.mu.Unlock()
						cancel()
						if p != nil {
							p.Kill()
						}
					})
				},
			}
		},
	})
	if err != nil {
		return nil, err
	}
	started.id = id
	return started, nil
}

// processOutcome maps a settled process onto the job outcome vocabulary
// (dsh processOutcome): killed stays killed, everything else completes
// with the exit code as detail — a nonzero exit is reported, not failed.
func processOutcome(p *Process) jobs.JobOutcome {
	res, err := p.Result()
	if err != nil {
		return jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: err.Error()}
	}
	if p.Status() == ProcessKilled {
		if res.Signal != "" {
			return jobs.JobOutcome{Status: jobs.JobStatusKilled, Detail: "signal: " + res.Signal}
		}
		return jobs.JobOutcome{Status: jobs.JobStatusKilled, Detail: "killed before exit"}
	}
	return jobs.JobOutcome{Status: jobs.JobStatusCompleted, Detail: fmt.Sprintf("exit code: %d", res.ExitCode)}
}

// waitOnJob waits on a registered foreground command until it settles
// or the timeout passes (dsh waitOnJob).
func (t *shellTool) waitOnJob(ctx context.Context, registry jobs.JobRegistry, started *startedJob, rc tools.RunContext, timeout time.Duration) (losslessjson.Value, error) {
	owner := started.owner
	// stop kills the job on this call's own account and stays on it
	// until it settles, so no completion notice follows a result this
	// call already carries; the record then leaves with the call.
	stop := func(reason string) {
		_, _ = registry.Kill(started.id, owner, reason)
		settled, _ := registry.Wait(started.id, &jobs.WaitOption{TimeoutMs: timeout.Milliseconds()}, owner)
		if !live(settled.Status) || !started.foreground.Abandon() {
			_ = registry.Remove(started.id, owner)
		}
	}
	view, _ := registry.Wait(started.id, &jobs.WaitOption{TimeoutMs: timeout.Milliseconds(), Signal: ctx}, owner)
	if ctx.Err() != nil && live(view.Status) {
		// The caller aborted: the command goes with the call, as under
		// the deadline kill.
		stop("tool call aborted")
		return nil, context.Canceled
	}
	if live(view.Status) && started.process() == nil {
		// Expired while preparation still ran: nothing is running to keep.
		stop("timed out during preparation")
		return foregroundValue(Result{TimedOut: true, TimeoutMs: timeout.Milliseconds(), ExitCode: -1}, ""), nil
	}
	if live(view.Status) {
		// The wait timed out: the job keeps running. One consuming read
		// seeds the result with the output so far, so job_output
		// continues exactly where this result stops.
		read, err := registry.Read(started.id, owner)
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil && live(read.Snapshot.Status) {
			stop("tool call aborted")
			return nil, context.Canceled
		}
		// Consume the initial output before handing off. If settlement won,
		// return the foreground result instead of advertising a finished job.
		if started.foreground.Promote() {
			output := jobs.RenderModelDelta(read.Chunks, read.Lossy, read.Snapshot.SpillPaths)
			return toValue(map[string]any{
				"kind":      "promoted",
				"jobId":     string(started.id),
				"timeoutMs": timeout.Milliseconds(),
				"output":    output,
			}), nil
		}
		view, err = registry.Get(started.id, owner)
		if err != nil {
			return nil, err
		}
	}
	// Settled while the call waited: the model never saw the id, so the
	// record leaves the registry with this result.
	_ = registry.Remove(started.id, owner)
	p := started.process()
	if p == nil {
		return nil, errors.New(view.Detail)
	}
	res, err := p.Result()
	if err != nil {
		return nil, err
	}
	return foregroundValue(res, started.stoppedReason()), nil
}

func live(s jobs.JobStatus) bool {
	return s == jobs.JobStatusRunning || s == jobs.JobStatusStopping
}

func toValue(m map[string]any) losslessjson.Value {
	bs, _ := json.Marshal(m)
	return losslessjson.MustUnmarshal(bs)
}

// foregroundValue is the canonical foreground result (dsh
// canonicalBashResult + kind).
func foregroundValue(r Result, stopped string) losslessjson.Value {
	out := func(o CollectedOutput) map[string]any {
		m := map[string]any{"text": o.Text, "truncated": o.Truncated}
		if o.SpillPath != "" {
			m["spillPath"] = o.SpillPath
		}
		return m
	}
	var exit, signal any = r.ExitCode, nil
	if r.Signal != "" {
		exit, signal = nil, r.Signal
	}
	m := map[string]any{
		"kind":      "foreground",
		"exitCode":  exit,
		"signal":    signal,
		"timedOut":  r.TimedOut,
		"aborted":   r.Aborted,
		"timeoutMs": r.TimeoutMs,
		"stdout":    out(r.Stdout),
		"stderr":    out(r.Stderr),
	}
	if stopped != "" {
		m["stopped"] = stopped
	}
	return toValue(m)
}

func (t *shellTool) render(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	m, _ := value.(map[string]any)
	switch m["kind"] {
	case "background":
		id, _ := m["jobId"].(string)
		return []llm.ContentBlock{llm.NewTextBlock("started background job " + id)}, nil
	case "promoted":
		id, _ := m["jobId"].(string)
		out, _ := m["output"].(string)
		ms, _ := numberOf(m["timeoutMs"])
		return []llm.ContentBlock{llm.NewTextBlock(RenderPromoted(id, ms, out))}, nil
	}
	res, _ := ValueToResult(value)
	stopped, _ := m["stopped"].(string)
	return []llm.ContentBlock{llm.NewTextBlock(RenderResultStopped(res, stopped))}, nil
}

func numberOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}
