package jobcontroller

import (
	"encoding/json"
	"errors"
	"time"

	"gocordis/cordis"

	"go-harness/core/jobs"
	gateway "go-harness/host/typert/gateway"
	"go-harness/util/wire"
)

// Wire requests (dsh job-controller types.ts). Each method takes one
// `request` parameter; DecodeEnvelope unwraps {args:{request:{...}}}.
type jobListReq struct {
	SessionID string `json:"sessionId"`
}

type jobKillReq struct {
	SessionID string `json:"sessionId"`
	JobID     string `json:"jobId"`
}

type jobFollowReq struct {
	SessionID string `json:"sessionId"`
	JobID     string `json:"jobId"`
	From      *int64 `json:"from"`
}

// jobView encodes a snapshot as dsh JobView.
func jobView(s jobs.JobSnapshot) map[string]any {
	output := map[string]any{"total": s.OutputTotal, "earliest": s.OutputEarliest}
	if len(s.SpillPaths) > 0 {
		output["spillPaths"] = s.SpillPaths
	}
	v := map[string]any{
		"id":        string(s.ID),
		"kind":      string(s.Kind),
		"label":     s.Label,
		"status":    string(s.Status),
		"startedAt": s.StartedAt,
		"output":    output,
	}
	if s.OwnerSession != "" {
		v["owner"] = s.OwnerSession
	}
	if s.OutputLimitBytes > 0 {
		v["outputLimitBytes"] = s.OutputLimitBytes
	}
	if s.Progress != "" {
		v["progress"] = s.Progress
	}
	if s.Detail != "" {
		v["detail"] = s.Detail
	}
	if s.FinishedAt > 0 {
		v["finishedAt"] = s.FinishedAt
	}
	return v
}

func isTerminal(s jobs.JobStatus) bool {
	return s != jobs.JobStatusRunning && s != jobs.JobStatusStopping
}

// rows lists the caller's visible jobs as JobViews.
func (c *Controller) rows(caller jobs.AgentRef) []map[string]any {
	snaps := c.jobs.List(caller)
	out := make([]map[string]any, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, jobView(s))
	}
	return out
}

// serveList streams whole-set `rows` frames (dsh streamJobRows): one on
// open, then one after each coalesced burst of lifecycle changes visible
// to the session. Output appends never refresh the roster. The stream
// has no natural end.
func (c *Controller) serveList(payload json.RawMessage, abort <-chan struct{}, write func(any) error) *gateway.RpcError {
	var req jobListReq
	if err := gateway.DecodeEnvelope(payload, &req); err != nil || req.SessionID == "" {
		return gateway.NewRpcError(gateway.CodeBadRequest, "job/list: sessionId is required")
	}
	caller := callerFor(req.SessionID)
	wake := make(chan struct{}, 1)
	// Subscribe before the first read so a change between the read and the
	// wait cannot be missed.
	dispose := c.jobs.OnJobsChanged(func(owner jobs.AgentRef) {
		if owner == nil || owner.ID() == req.SessionID {
			signal(wake)
		}
	})
	defer dispose()
	_ = write(map[string]any{"type": "rows", "jobs": c.rows(caller)})
	for {
		select {
		case <-abort:
			return nil
		case <-wake:
		}
		// Let a burst of changes settle into one frame.
		select {
		case <-abort:
			return nil
		case <-time.After(time.Duration(c.flushMs) * time.Millisecond):
		}
		_ = write(map[string]any{"type": "rows", "jobs": c.rows(caller)})
	}
}

// signal records one wake without blocking (dsh OutputWaiter.wake).
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// serveFollow streams one job's retained output from an absolute byte
// offset, then its terminal status once settled and drained (dsh
// observeJobOutput): `opened`, coalesced `output` frames, `status`.
// Reads are non-consuming (ReadAt), so the model's cursor and
// completion notice are unaffected. A removal mid-stream closes it with
// the last known status.
func (c *Controller) serveFollow(payload json.RawMessage, abort <-chan struct{}, write func(any) error) *gateway.RpcError {
	var req jobFollowReq
	if err := gateway.DecodeEnvelope(payload, &req); err != nil || req.JobID == "" {
		return gateway.NewRpcError(gateway.CodeBadRequest, "job/follow: jobId is required")
	}
	if req.From != nil && *req.From < 0 {
		return gateway.NewRpcError(gateway.CodeBadRequest, "job/follow: from must be a non-negative integer")
	}
	caller := callerFor(req.SessionID)
	id := jobs.JobID(req.JobID)
	wake := make(chan struct{}, 1)
	// Subscribe before the first read so an append between the anchor
	// read and the wait cannot be missed.
	disposeOut := c.jobs.OnJobOutput(func(changed jobs.JobID, _ string, _ int64) {
		if changed == id {
			signal(wake)
		}
	})
	defer disposeOut()
	disposeChanged := c.jobs.OnJobsChanged(func(jobs.AgentRef) { signal(wake) })
	defer disposeChanged()

	job, err := c.jobs.Get(id, caller)
	if err != nil {
		return notFound(req.SessionID, req.JobID, err)
	}
	cursor := job.OutputEarliest
	if req.From != nil {
		cursor = *req.From
	}
	_ = write(map[string]any{"type": "opened", "job": jobView(job), "from": cursor})
	for {
		read, err := c.jobs.ReadAt(id, cursor, caller)
		if err != nil {
			// Removed while followed: close with its last known status.
			_ = write(map[string]any{"type": "status", "job": jobView(job)})
			return nil
		}
		if len(read.Chunks) > 0 || read.Lossy {
			for _, f := range outputFrames(read.Chunks, read.Next, read.Lossy, c.maxFrameBytes) {
				_ = write(f)
			}
		}
		cursor = read.Next
		if next, err := c.jobs.Get(id, caller); err == nil {
			job = next
		}
		if isTerminal(job.Status) && cursor >= job.OutputTotal {
			_ = write(map[string]any{"type": "status", "job": jobView(job)})
			return nil
		}
		select {
		case <-abort:
			return nil
		case <-wake:
		}
		// Let a burst accumulate so producer chatter becomes bounded frames.
		select {
		case <-abort:
			return nil
		case <-time.After(time.Duration(c.flushMs) * time.Millisecond):
		}
	}
}

// outputFrames splits one read into `output` frames along the soft
// per-frame byte budget (dsh outputFrames): accumulated chunks flush
// once the budget is met; one larger chunk ships whole. Only the first
// frame carries `lossy`.
func outputFrames(chunks []jobs.JobChunk, next int64, lossy bool, maxBytes int) []map[string]any {
	var frames []map[string]any
	var batch []any
	batchBytes := 0
	flagged := lossy
	emit := func(end int64) {
		f := map[string]any{"type": "output", "chunks": batch, "next": end}
		if flagged {
			f["lossy"] = true
		}
		frames = append(frames, f)
		flagged = false
		batch = nil
		batchBytes = 0
	}
	for _, ch := range chunks {
		batch = append(batch, chunkWire(ch))
		batchBytes += len(ch.Text)
		if batchBytes >= maxBytes {
			emit(ch.At + int64(len(ch.Text)))
		}
	}
	if len(batch) > 0 || flagged {
		if batch == nil {
			batch = []any{}
		}
		emit(next)
	}
	return frames
}

// chunkWire encodes one ring chunk as dsh JobChunk.
func chunkWire(ch jobs.JobChunk) map[string]any {
	m := map[string]any{"at": ch.At, "text": ch.Text}
	if ch.Channel != "" {
		m["channel"] = ch.Channel
	}
	if ch.GapBefore {
		m["gapBefore"] = true
	}
	return m
}

// handleKill kills one job the session can see on a human's behalf (dsh
// JobController.kill): unknown or invisible jobs are job/not-found.
func (c *Controller) handleKill(_ *cordis.Context, req jobKillReq) (any, *gateway.RpcError) {
	if req.SessionID == "" || req.JobID == "" {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "job/kill: sessionId and jobId are required")
	}
	caller := callerFor(req.SessionID)
	id := jobs.JobID(req.JobID)
	if _, err := c.jobs.Get(id, caller); err != nil {
		return nil, notFound(req.SessionID, req.JobID, err)
	}
	outcome, err := c.jobs.Kill(id, caller, wire.Canceled+" by the user")
	if err != nil {
		if errors.Is(err, jobs.ErrJobNotFound) {
			return nil, notFound(req.SessionID, req.JobID, err)
		}
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	return map[string]any{"outcome": outcome}, nil
}
