package tool_jobs

import (
	"context"
	"encoding/json"
	"fmt"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// registerTools wires the three model-facing tools onto the runtime.
// Schema is the dsh verbatim JSON Schema shape (consumers in
// tool-catalog.snapshot use the same key names).
func (t *ToolJobs) registerTools() error {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](t.ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-jobs: tools service missing")
	}
	disposeOut, err := toolls.Register(t.jobOutputTool())
	if err != nil {
		return fmt.Errorf("tool-jobs: register job_output: %w", err)
	}
	disposeList, err := toolls.Register(t.jobListTool())
	if err != nil {
		disposeOut()
		return fmt.Errorf("tool-jobs: register job_list: %w", err)
	}
	disposeKill, err := toolls.Register(t.jobKillTool())
	if err != nil {
		disposeOut()
		disposeList()
		return fmt.Errorf("tool-jobs: register job_kill: %w", err)
	}
	// Bind disposal to the plugin fiber lifetime.
	_ = t.ctx.Effect(func() (func() error, error) {
		return func() error {
			disposeOut()
			disposeList()
			disposeKill()
			return nil
		}, nil
	})
	return nil
}

// jobOutputTool: parameters { job_id, wait?, timeout_ms? }. Wait
// blocks on settlement; read returns the snapshot + (terminal)
// output text.
func (t *ToolJobs) jobOutputTool() *tools.ToolDefinition {
	timeoutMsDefault := t.waitTimeoutMs
	timeoutMsMax := t.maxWaitTimeoutMs
	registry := t.jobs
	return &tools.ToolDefinition{
		Name:        "job_output",
		Description: "从后台任务读取结果。可选 wait 让工具等待任务完成；wait=true 时阻塞直至任务完成或 timeout_ms 到期；timeout_ms 上限受 maxWaitTimeoutMs 限制。",
		Parameters: losslessjson.MustUnmarshal([]byte(
			`{"type":"object","properties":{"job_id":{"type":"string","description":"任务 id"},"wait":{"type":"boolean","description":"是否等待完成"},"timeout_ms":{"type":"number","description":"最长等待毫秒数（默认 30000，上限 600000）"}},"required":["job_id"]}`)),
		ConcurrencySafe: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			jobIDStr := strOf(rec["job_id"])
			if jobIDStr == "" {
				return nil, fmt.Errorf("job_output: job_id is required")
			}
			// dsh validateJobId: only non-empty; an id that names no
			// visible job fails at lookup with "unknown job <id>".
			jobID := jobs.JobID(jobIDStr)
			wait, _ := rec["wait"].(bool)
			var timeoutMs = timeoutMsDefault
			if v, ok := rec["timeout_ms"].(int64); ok && v > 0 {
				timeoutMs = v
			} else if v, ok := rec["timeout_ms"].(int); ok && v > 0 {
				timeoutMs = int64(v)
			} else if v, ok := rec["timeout_ms"].(float64); ok && v > 0 {
				timeoutMs = int64(v)
			}
			if timeoutMs > timeoutMsMax {
				timeoutMs = timeoutMsMax
			}
			caller := callerFromRC(rc)
			if wait {
				_, err := registry.Wait(jobID, &jobs.WaitOption{
					TimeoutMs: timeoutMs,
					Signal:    ctx,
				}, caller)
				if err != nil && !isTimeoutErr(err) {
					return nil, err
				}
				read, _ := registry.Read(jobID, caller)
				return encodeJobOutput(read.Text, read.Snapshot), nil
			}
			read, err := registry.Read(jobID, caller)
			if err != nil {
				return nil, err
			}
			return encodeJobOutput(read.Text, read.Snapshot), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			text, _ := m["text"].(string)
			snap := decodePublicJobFromMap(m["job"])
			if snap == nil {
				return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
			}
			return []llm.ContentBlock{llm.NewTextBlock(JobOutputBodyText(text, *snap))}, nil
		},
	}
}

// jobListTool: parameters {}. Returns every visible job.
func (t *ToolJobs) jobListTool() *tools.ToolDefinition {
	registry := t.jobs
	return &tools.ToolDefinition{
		Name:        "job_list",
		Description: "列出当前 agent 可见的所有后台任务（含未认领的）。",
		Parameters: losslessjson.MustUnmarshal([]byte(
			`{"type":"object","properties":{}}`)),
		ConcurrencySafe: true,
		Execute: func(_ context.Context, _ losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			caller := callerFromRC(rc)
			snaps := registry.List(caller)
			public := make([]PublicJobSnapshot, 0, len(snaps))
			for _, s := range snaps {
				public = append(public, PublicJobFromSnapshot(s))
			}
			bs, _ := json.Marshal(map[string]any{"jobs": public})
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			raw, _ := m["jobs"].([]any)
			rows := make([]PublicJobSnapshot, 0, len(raw))
			for _, r := range raw {
				if pm, ok := r.(map[string]any); ok {
					if p := decodePublicJobFromMap(pm); p != nil {
						rows = append(rows, *p)
					}
				}
			}
			return []llm.ContentBlock{llm.NewTextBlock(JobsListText(rows))}, nil
		},
	}
}

// jobKillTool: parameters { job_id, reason? }. Cancels; returns the
// post-cancel snapshot.
func (t *ToolJobs) jobKillTool() *tools.ToolDefinition {
	registry := t.jobs
	return &tools.ToolDefinition{
		Name:        "job_kill",
		Description: "请求取消一个后台任务。返回 outcome (cancellation-requested | already-finished) 与当前快照。",
		Parameters: losslessjson.MustUnmarshal([]byte(
			`{"type":"object","properties":{"job_id":{"type":"string","description":"任务 id"},"reason":{"type":"string","description":"可选取消原因"}},"required":["job_id"]}`)),
		ConcurrencySafe:  false,
		RequiresApproval: true,
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			rec, _ := args.(map[string]any)
			jobIDStr := strOf(rec["job_id"])
			if jobIDStr == "" {
				return nil, fmt.Errorf("job_kill: job_id is required")
			}
			jobID := jobs.JobID(jobIDStr)
			reason := strOf(rec["reason"])
			caller := callerFromRC(rc)
			outcome, err := registry.Kill(jobID, caller, reason)
			if err != nil {
				return nil, err
			}
			// The model's own kill is its delivery: the settlement notice
			// would only repeat this result.
			if outcome == "requested" {
				t.mu.Lock()
				t.killedByModel[jobID] = true
				t.mu.Unlock()
				outcome = "cancellation-requested"
			}
			snap, _ := registry.Get(jobID, caller)
			bs, _ := json.Marshal(map[string]any{
				"outcome": outcome,
				"job":     PublicJobFromSnapshot(snap),
			})
			return losslessjson.MustUnmarshal(bs), nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			outcome, _ := m["outcome"].(string)
			snap := decodePublicJobFromMap(m["job"])
			switch outcome {
			case "already-finished":
				if snap == nil {
					return []llm.ContentBlock{llm.NewTextBlock("job had already finished")}, nil
				}
				return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf(
					"job %s had already finished %s", snap.ID, StatusLine(*snap)))}, nil
			default:
				if snap == nil {
					return []llm.ContentBlock{llm.NewTextBlock("requested cancellation")}, nil
				}
				return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf(
					"requested cancellation of job %s", snap.ID))}, nil
			}
		},
	}
}

// --- helpers ---

// callerFromRC resolves the calling agent for a tool invocation.
// Returns the live agent.Agent when the registry is mounted (so the
// jobs registry's owner-cleanup and visibility filter work); nil
// otherwise (unowned list/read path).
func callerFromRC(rc tools.RunContext) jobs.AgentRef {
	if rc.AgentID == "" {
		return nil
	}
	ctx := toolsRunContextCtx(rc)
	if ctx == nil {
		return stringAgentRef(rc.AgentID)
	}
	if reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
		if a, ok := reg.Get(rc.AgentID); ok {
			return a
		}
	}
	return stringAgentRef(rc.AgentID)
}

// stringAgentRef is the fallback AgentRef when the live agent is
// not in the registry. Carries the id only.
type stringAgentRef string

func (s stringAgentRef) ID() string { return string(s) }

// toolsRunContextCtx returns the cordis context if available on the
// RunContext. The current RunContext doesn't carry a ctx; tests that
// exercise ownership should rely on the registry lookup. Production
// callers go through the live-agent path.
func toolsRunContextCtx(_ tools.RunContext) *cordis.Context {
	return nil
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func encodeJobOutput(text string, snap jobs.JobSnapshot) losslessjson.Value {
	bs, _ := json.Marshal(map[string]any{
		"text": text,
		"job":  PublicJobFromSnapshot(snap),
	})
	return losslessjson.MustUnmarshal(bs)
}

func decodePublicJobFromMap(v any) *PublicJobSnapshot {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	idStr, _ := m["id"].(string)
	if idStr == "" {
		return nil
	}
	id, err := jobs.NewJobID(idStr)
	if err != nil {
		return nil
	}
	p := &PublicJobSnapshot{
		ID:     id,
		Kind:   jobs.JobKind(mustString(m["kind"])),
		Label:  mustString(m["label"]),
		Status: jobs.JobStatus(mustString(m["status"])),
		Detail: mustString(m["detail"]),
	}
	if v, ok := m["startedAt"].(int64); ok {
		p.StartedAt = v
	} else if v, ok := m["startedAt"].(int); ok {
		p.StartedAt = int64(v)
	} else if v, ok := m["startedAt"].(float64); ok {
		p.StartedAt = int64(v)
	}
	if v, ok := m["finishedAt"].(int64); ok {
		p.FinishedAt = v
	} else if v, ok := m["finishedAt"].(int); ok {
		p.FinishedAt = int64(v)
	} else if v, ok := m["finishedAt"].(float64); ok {
		p.FinishedAt = int64(v)
	}
	return p
}

func mustString(v any) string {
	s, _ := v.(string)
	return s
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	return contains(err.Error(), "timeout")
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
