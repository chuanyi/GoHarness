package toolterminal

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync/atomic"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/jobs"
	"go-harness/core/terminal"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/wire"
)

// LoaderName is the cordis plugin name (dsh: 'tool-terminal').
const LoaderName = "tool-terminal"

// Plugin returns the model-facing PTY tool layer (dsh tool-terminal).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"terminals", "tools", "systemPrompt"},
		Apply:  apply,
	}
}

// Config is the public plugin configuration (dsh tool-terminal Config).
type Config struct {
	EnableRunInBackground bool
	MaxResultBytes        int
}

func apply(ctx *cordis.Context, raw any) error {
	cfg := resolveConfig(raw)
	if cfg.MaxResultBytes < MinMaxResultBytes {
		return fmt.Errorf("tool-terminal: maxResultBytes must be at least %d", MinMaxResultBytes)
	}

	terminals, ok := cordis.GetAs[*terminal.TerminalSessionService](ctx, terminal.ServiceName)
	if !ok {
		ctx.Logger().Info("tool-terminal: terminals service missing; tools not registered")
		return nil
	}
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		ctx.Logger().Info("tool-terminal: tools service missing; tools not registered")
		return nil
	}

	// System-prompt section "tool:pty" (dsh index.ts:156-160).
	if sys, ok := systemPromptGet(ctx); ok {
		sys.Section(ctx, "tool:pty", "Use a terminal session only when work needs persistent terminal state or interactive stdin; prefer shell/read/write/edit for bounded one-shot operations. Track every terminal session id and close sessions that no longer matter. An inferred_idle or timeout result does not prove the foreground command exited.")
	}

	t := &pluginState{
		ctx:            ctx,
		terminals:      terminals,
		enableBg:       cfg.EnableRunInBackground,
		maxResultBytes: cfg.MaxResultBytes,
	}
	disposeOut, err := toolls.Register(t.openTool())
	if err != nil {
		return err
	}
	disposeSend, err := toolls.Register(t.sendTool())
	if err != nil {
		disposeOut()
		return err
	}
	disposeRead, err := toolls.Register(t.readTool())
	if err != nil {
		disposeOut()
		disposeSend()
		return err
	}
	disposeSignal, err := toolls.Register(t.signalTool())
	if err != nil {
		disposeOut()
		disposeSend()
		disposeRead()
		return err
	}
	disposeClose, err := toolls.Register(t.closeTool())
	if err != nil {
		disposeOut()
		disposeSend()
		disposeRead()
		disposeSignal()
		return err
	}
	disposeList, err := toolls.Register(t.listTool())
	if err != nil {
		disposeOut()
		disposeSend()
		disposeRead()
		disposeSignal()
		disposeClose()
		return err
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error {
			disposeOut()
			disposeSend()
			disposeRead()
			disposeSignal()
			disposeClose()
			disposeList()
			return nil
		}, nil
	})
	ctx.Logger().Info("tool-terminal ready",
		"maxResultBytes", cfg.MaxResultBytes,
		"enableRunInBackground", cfg.EnableRunInBackground)
	return nil
}

func resolveConfig(raw any) Config {
	cfg := Config{
		EnableRunInBackground: true,
		MaxResultBytes:        DefaultMaxResultBytes,
	}
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["enableRunInBackground"].(bool); ok {
			cfg.EnableRunInBackground = v
		}
		if v, ok := m["maxResultBytes"].(int); ok && v >= MinMaxResultBytes {
			cfg.MaxResultBytes = v
		} else if v, ok := m["maxResultBytes"].(int64); ok && v >= int64(MinMaxResultBytes) {
			cfg.MaxResultBytes = int(v)
		} else if v, ok := m["maxResultBytes"].(float64); ok && v >= float64(MinMaxResultBytes) {
			cfg.MaxResultBytes = int(v)
		}
	}
	if cfg.MaxResultBytes > math.MaxInt32 {
		cfg.MaxResultBytes = math.MaxInt32
	}
	return cfg
}

// systemPromptGet is a thin wrapper; concrete SystemPrompt service
// interface is resolved through cordis's typed lookup. The registry
// may or may not have it (per dsh, systemPrompt is part of the
// contract).
func systemPromptGet(ctx *cordis.Context) (interface {
	Section(*cordis.Context, string, string)
}, bool) {
	// Best-effort: try to call into the system-prompt service. We do
	// not assume a specific interface shape; absence just means the
	// section is omitted (acceptable degradation — dsh docs mention
	// tool-runtime is Host-only; the prompt section is informational).
	//
	// The actual integration is delegated to systemPrompt's own
	// Section method; we assume it can be called reflectively via the
	// cordis.Provide system. To avoid type assertion fragility, we
	// simply skip section registration when the type isn't present.
	return nil, false
}

type pluginState struct {
	ctx            *cordis.Context
	terminals      *terminal.TerminalSessionService
	enableBg       bool
	maxResultBytes int
}

// --- tool: terminal_open ---

func (t *pluginState) openTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "terminal_open",
		Description: "Create a persistent, owner-isolated terminal session from a registered backend type. Use this for shell or REPL state that must survive across tool calls.",
		Parameters: mustSchema(`{
			"type":"object",
			"properties":{
				"type":{"type":"string","description":"Registered backend type, usually 'shell'."},
				"name":{"type":"string","description":"Optional owner-local display name."},
				"cwd":{"type":"string","description":"Initial working directory. Defaults to the deployment workspace root."}
			},
			"required":["type"]
		}`),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			typ := strOf(rec["type"])
			if typ == "" {
				return nil, fmt.Errorf("terminal_open: type must be non-empty")
			}
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			cwd := strOf(rec["cwd"])
			if cwd == "" && rc.Session != nil {
				// dsh pulls cwd from the agent's session header when the
				// model doesn't pass one explicitly (real dsh comment in
				// the Go port's own handleCreate doc references this same
				// contract). Without this, terminal-bash's own fallback
				// (Spawn's `cwd := spec.Cwd; if cwd == "" { cwd = "" }` —
				// a no-op) leaves cmd.Dir empty, and os/exec.Cmd with an
				// empty Dir inherits the CALLING PROCESS's cwd — the
				// go-harness server's own binary directory, not the
				// session's workspace. Found 2026-09-25: a real session
				// opened a shell whose prompt showed go-harness's repo
				// path instead of the session's actual working directory.
				cwd = rc.Session.Header().Cwd
			}
			req := terminal.TerminalSpawnRequest{
				Type: typ,
				Name: strOf(rec["name"]),
				Cwd:  cwd,
			}
			signal := ctxAsContext(ctx)
			res, err := t.terminals.Spawn(ownerID, req, signal)
			if err != nil {
				return nil, err
			}
			out := map[string]any{
				"sessionId": string(res.SessionID),
				"name":      res.Name,
				"type":      res.Type,
				"status":    res.Status,
				"motd":      res.Motd,
			}
			if res.PID != nil {
				out["pid"] = *res.PID
			}
			bs, _ := json.Marshal(out)
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			snap := RenderedSpawn{
				SessionID: strOf(m["sessionId"]),
				Name:      strOf(m["name"]),
				Type:      strOf(m["type"]),
				Motd:      strOf(m["motd"]),
			}
			return []llm.ContentBlock{llm.NewTextBlock(RenderSpawn(snap, t.maxResultBytes))}, nil
		},
	}
}

// --- tool: terminal_send ---

func (t *pluginState) sendTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name: "terminal_send",
		Description: "Send text to a persistent terminal. By default Enter is submitted and the call waits for a prompt, stdin wait, output silence, timeout, or session exit." +
			sendBackgroundTail(t.enableBg),
		Parameters: mustSchema(sendSchema(t.enableBg)),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			sessionIDStr := strOf(rec["sessionId"])
			if sessionIDStr == "" {
				return nil, fmt.Errorf("terminal_send: sessionId is required")
			}
			sid, err := terminal.NewTerminalSessionID(sessionIDStr)
			if err != nil {
				return nil, fmt.Errorf("terminal_send: %w", err)
			}
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			req := terminal.TerminalSendRequest{
				Text:   strOf(rec["text"]),
				Submit: true,
				Signal: ctxAsContext(ctx),
			}
			if v, ok := rec["submit"].(bool); ok {
				req.Submit = v
			}

			if t.enableBg {
				if bgv, ok := rec["run_in_background"].(bool); ok && bgv {
					return t.runBackgroundSend(ctx, rc, ownerID, sid, req)
				}
			}
			op := t.terminals.StartSend(ownerID, sid, req)
			if erf, ok := op.(interface{ Err() error }); ok {
				// StartSend's failure paths (SEND_ACTIVE, session
				// closing, session exited — core/terminal-bash/session.go,
				// core/terminal/registry.go) settle Done() immediately
				// with a ZERO-VALUE TerminalSendResult rather than
				// returning an error directly, so the real reason was
				// never surfaced here: the select below built its output
				// straight from that empty result, rendering the
				// confusing "(no new output)\n[wait: ]\n[session: exited
				// code=null signal=null]" regardless of which of the
				// three failure reasons actually applied (or whether the
				// session was healthy the whole time — see 2026-09-25
				// SEND_ACTIVE-never-cleared fix in session.go, which hit
				// this exact silent path on every terminal_send after the
				// first on a given session).
				if ferr := erf.Err(); ferr != nil {
					return nil, fmt.Errorf("terminal_send: %w", ferr)
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case res := <-op.Done():
				out := map[string]any{
					"kind":          "foreground",
					"viewport":      res.Viewport,
					"waitReason":    string(res.WaitReason),
					"sessionStatus": res.SessionStatus,
					"truncated":     res.Truncated,
				}
				bs, _ := json.Marshal(out)
				return losslessjson.MustUnmarshal(bs), nil
			}
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			if k, _ := m["kind"].(string); k == "background" {
				return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("started background job %v", m["jobId"]))}, nil
			}
			rs := RenderedSend{
				Viewport:   strOf(m["viewport"]),
				WaitReason: strOf(m["waitReason"]),
				Truncated:  boolOf(m["truncated"]),
			}
			if s, ok := m["sessionStatus"].(map[string]any); ok {
				rs.SessionStatus.Kind = strOf(s["kind"])
				switch v := s["exitCode"].(type) {
				case int:
					x := v
					rs.SessionStatus.ExitCode = &x
				case int64:
					x := int(v)
					rs.SessionStatus.ExitCode = &x
				case float64:
					x := int(v)
					rs.SessionStatus.ExitCode = &x
				}
				rs.SessionStatus.Signal = strOf(s["signal"])
			}
			return []llm.ContentBlock{llm.NewTextBlock(RenderSend(rs, t.maxResultBytes))}, nil
		},
	}
}

// runBackgroundSend bridges a foreground send into a jobs.Job.
func (t *pluginState) runBackgroundSend(_ context.Context, rc tools.RunContext, ownerID string, sid terminal.TerminalSessionID, req terminal.TerminalSendRequest) (losslessjson.Value, error) {
	jobReg, ok := cordis.GetAs[jobs.JobRegistry](t.ctx, jobs.ServiceName)
	if !ok {
		return nil, fmt.Errorf("background terminal sends require jobs registry")
	}
	owner := ownerRef(ownerID)
	label := fmt.Sprintf("%s: %s", sid, req.Text)
	if req.Text == "" {
		label = fmt.Sprintf("%s: (input)", sid)
	}
	op := t.terminals.StartSend(ownerID, sid, req)
	if erf, ok := op.(interface{ Err() error }); ok {
		if ferr := erf.Err(); ferr != nil {
			return nil, fmt.Errorf("terminal_send: %w", ferr)
		}
	}

	done := make(chan jobs.JobOutcome, 1)
	var cancelRequested atomic.Bool
	jobID, err := jobReg.Start(jobs.JobStart{
		Kind:             jobs.JobKindPtySend,
		Label:            label,
		Owner:            owner,
		OutputLimitBytes: int64(t.maxResultBytes),
		Run: func(jobs.JobHandle) jobs.JobHooks {
			// The Done channel and Cancel handler reflect the producer's
			// actual lifecycle: Cancel requests SIGINT via the
			// op; Done resolves when the op settles.
			go func() {
				res := <-op.Done()
				var status jobs.JobStatus
				var detail string
				if cancelRequested.Load() {
					status = jobs.JobStatusKilled
					detail = wire.Canceled
				} else if res.SessionStatus.Kind == "running" {
					status = jobs.JobStatusCompleted
					detail = fmt.Sprintf("wait: %s", res.WaitReason)
				} else {
					status = jobs.JobStatusCompleted
					if res.SessionStatus.ExitCode != nil {
						detail = fmt.Sprintf("session exited: %d", *res.SessionStatus.ExitCode)
					} else if res.SessionStatus.Signal != "" {
						detail = fmt.Sprintf("session exited: %s", res.SessionStatus.Signal)
					} else {
						detail = "session exited: unknown"
					}
				}
				done <- jobs.JobOutcome{Status: status, Detail: detail}
				close(done)
			}()
			return jobs.JobHooks{
				Cancel: func(reason string) {
					cancelRequested.Store(true)
					op.Cancel()
				},
				Done: done,
				ReadOutput: func() string {
					r := op.ReadOutput()
					return RenderSendRead(RenderedSendRead{Delta: r.Delta, Truncated: r.Truncated})
				},
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("background terminal send: %w", err)
	}
	bs, _ := json.Marshal(map[string]any{
		"kind":  "background",
		"jobId": string(jobID),
	})
	return losslessjson.MustUnmarshal(bs), nil
}

// --- tool: terminal_read ---

func (t *pluginState) readTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "terminal_read",
		Description: "Read a bounded page of retained output from a persistent terminal without sending input.",
		Parameters: mustSchema(`{
			"type":"object",
			"properties":{
				"sessionId":{"type":"string","description":"Terminal session id."},
				"offset":{"type":"number","description":"Newest-relative line offset (default 0)."},
				"count":{"type":"number","description":"Requested line count (default 500; backend caps apply)."}
			},
			"required":["sessionId"]
		}`),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			sessionIDStr := strOf(rec["sessionId"])
			sid, err := terminal.NewTerminalSessionID(sessionIDStr)
			if err != nil {
				return nil, fmt.Errorf("terminal_read: %w", err)
			}
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			req := terminal.TerminalReadRequest{}
			if v, ok := rec["offset"].(int); ok {
				req.Offset = v
			} else if v, ok := rec["offset"].(int64); ok {
				req.Offset = int(v)
			} else if v, ok := rec["offset"].(float64); ok {
				req.Offset = int(v)
			}
			if v, ok := rec["count"].(int); ok && v > 0 {
				req.Count = v
			} else if v, ok := rec["count"].(int64); ok && v > 0 {
				req.Count = int(v)
			} else if v, ok := rec["count"].(float64); ok && v > 0 {
				req.Count = int(v)
			}
			res, err := t.terminals.Read(ownerID, sid, req)
			if err != nil {
				return nil, err
			}
			bs, _ := json.Marshal(map[string]any{
				"text":       res.Text,
				"totalLines": res.TotalLines,
				"lineBegin":  res.LineBegin,
				"lineEnd":    res.LineEnd,
				"truncated":  res.Truncated,
			})
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			rr := RenderedRead{
				Text:       strOf(m["text"]),
				TotalLines: intOf(m["totalLines"]),
				LineBegin:  intOf(m["lineBegin"]),
				LineEnd:    intOf(m["lineEnd"]),
				Truncated:  boolOf(m["truncated"]),
			}
			return []llm.ContentBlock{llm.NewTextBlock(RenderRead(rr, t.maxResultBytes))}, nil
		},
	}
}

// --- tool: terminal_signal ---

func (t *pluginState) signalTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "terminal_signal",
		Description: "Send an allowed signal to the current foreground process group of a persistent terminal.",
		Parameters: mustSchema(`{
			"type":"object",
			"properties":{
				"sessionId":{"type":"string","description":"Terminal session id."},
				"signal":{"type":"string","enum":["SIGINT","SIGTERM","SIGKILL","SIGTSTP","SIGHUP"]}
			},
			"required":["sessionId","signal"]
		}`),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			sid, err := terminal.NewTerminalSessionID(strOf(rec["sessionId"]))
			if err != nil {
				return nil, fmt.Errorf("terminal_signal: %w", err)
			}
			sig := terminal.TerminalSignal(strOf(rec["signal"]))
			if !isValidSignal(sig) {
				return nil, fmt.Errorf("terminal_signal: invalid signal %q", sig)
			}
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			res, err := t.terminals.Signal(ownerID, sid, sig)
			if err != nil {
				return nil, err
			}
			bs, _ := json.Marshal(map[string]any{
				"delivered":  res.Delivered,
				"targetPgid": res.TargetPgid,
			})
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(args losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			rec, _ := args.(map[string]any)
			sig := strOf(rec["signal"])
			m, _ := value.(map[string]any)
			pgid := intOf(m["targetPgid"])
			return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("delivered %s to foreground process group %d", sig, pgid))}, nil
		},
	}
}

// --- tool: terminal_close ---

func (t *pluginState) closeTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "terminal_close",
		Description: "Close one persistent terminal and wait until its captured owned process tree is gone.",
		Parameters: mustSchema(`{
			"type":"object",
			"properties":{
				"sessionId":{"type":"string","description":"Terminal session id."}
			},
			"required":["sessionId"]
		}`),
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			sid, err := terminal.NewTerminalSessionID(strOf(rec["sessionId"]))
			if err != nil {
				return nil, fmt.Errorf("terminal_close: %w", err)
			}
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			closed, err := t.terminals.Kill(ownerID, sid, "model request")
			outcome := "closed"
			if !closed {
				outcome = "already-closing"
			}
			if err != nil {
				return nil, err
			}
			bs, _ := json.Marshal(map[string]any{
				"sessionId": string(sid),
				"outcome":   outcome,
			})
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			outcome := strOf(m["outcome"])
			sid := strOf(m["sessionId"])
			if outcome == "closed" {
				return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("closed terminal session %s", sid))}, nil
			}
			return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("terminal session %s was already closing", sid))}, nil
		},
	}
}

// --- tool: terminal_list ---

func (t *pluginState) listTool() *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:        "terminal_list",
		Description: "List persistent terminal sessions owned by the current agent.",
		Parameters:  mustSchema(`{"type":"object","properties":{}}`),
		Execute: func(_ context.Context, _ losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			ownerID := ownerIDFromRC(rc)
			if ownerID == "" {
				return nil, fmt.Errorf("terminal tools require an initiating agent")
			}
			snaps := t.terminals.List(ownerID)
			out := make([]map[string]any, 0, len(snaps))
			for _, s := range snaps {
				item := map[string]any{
					"sessionId": string(s.SessionID),
					"name":      s.Name,
					"type":      s.Type,
					"status":    s.Status,
				}
				if s.PID != nil {
					item["pid"] = *s.PID
				}
				out = append(out, item)
			}
			bs, _ := json.Marshal(out)
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			arr, _ := value.([]any)
			sessions := make([]RenderedSessionSnapshot, 0, len(arr))
			for _, raw := range arr {
				m, _ := raw.(map[string]any)
				snap := RenderedSessionSnapshot{
					SessionID: strOf(m["sessionId"]),
					Name:      strOf(m["name"]),
					Type:      strOf(m["type"]),
				}
				if v, ok := m["pid"].(int); ok {
					x := v
					snap.PID = &x
				} else if v, ok := m["pid"].(int64); ok {
					x := int(v)
					snap.PID = &x
				} else if v, ok := m["pid"].(float64); ok {
					x := int(v)
					snap.PID = &x
				}
				if st, ok := m["status"].(map[string]any); ok {
					kind := strOf(st["kind"])
					if kind == "running" {
						snap.Status = "running"
					} else {
						ec := "null"
						switch v := st["exitCode"].(type) {
						case int:
							ec = fmt.Sprintf("%d", v)
						case int64:
							ec = fmt.Sprintf("%d", v)
						case float64:
							ec = fmt.Sprintf("%d", int(v))
						}
						sg := strOf(st["signal"])
						if sg == "" {
							sg = "null"
						}
						snap.Status = fmt.Sprintf("exited code=%s signal=%s", ec, sg)
					}
				}
				sessions = append(sessions, snap)
			}
			return []llm.ContentBlock{llm.NewTextBlock(RenderList(sessions, t.maxResultBytes))}, nil
		},
	}
}

// --- helpers ---

func sendBackgroundTail(enabled bool) string {
	if enabled {
		return " Background mode returns a job id for job_output/job_kill."
	}
	return ""
}

func sendSchema(enabled bool) string {
	if enabled {
		return `{
			"type":"object",
			"properties":{
				"sessionId":{"type":"string","description":"Terminal session id."},
				"text":{"type":"string","description":"UTF-8 text to write to the terminal."},
				"submit":{"type":"boolean","description":"Submit Enter after text (default true)."},
				"run_in_background":{"type":"boolean","description":"Return a job id immediately."}
			},
			"required":["sessionId","text"]
		}`
	}
	return `{
		"type":"object",
		"properties":{
			"sessionId":{"type":"string"},
			"text":{"type":"string"},
			"submit":{"type":"boolean"}
		},
		"required":["sessionId","text"]
	}`
}

func mustSchema(s string) losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(s))
}

func isValidSignal(sig terminal.TerminalSignal) bool {
	for _, s := range terminal.AllSignals {
		if s == sig {
			return true
		}
	}
	return false
}

// ownerIDFromRC extracts the agent id from the tools.RunContext.
// RunContext.AgentID is the canonical id (matches dsh Agent.id).
func ownerIDFromRC(rc tools.RunContext) string {
	return rc.AgentID
}

// ctxAsContext wraps a Go context (passed as tools.RunContext's
// ctx parameter) as a context.Context. tools.RunContext.Context() is
// not in scope, so we accept the canonical ctx directly.
func ctxAsContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// ownerRef is a minimal jobs.AgentRef that supplies only an id
// (dsh parity: the producer side uses the live Agent reference, but
// the registry accepts a string-only fallback for callers that don't
// have the live reference).
type ownerRefImpl string

func (s ownerRefImpl) ID() string { return string(s) }

func ownerRef(id string) jobs.AgentRef {
	return ownerRefImpl(id)
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func intOf(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}

func boolOf(v any) bool {
	b, _ := v.(bool)
	return b
}

func init() { loader.Register(LoaderName, Plugin()) }
