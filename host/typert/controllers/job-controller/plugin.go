// Package jobcontroller ports dsh @deepseek-ai/dsh-api-job-controller
// (0.1.7): the `job` Remote namespace the browser's job list and output
// viewer read.
//
//   - job/list   (stream) — the jobs one session can see (its own plus every
//     unowned job) as whole-set `rows` frames: one on open, then one per
//     coalesced burst of lifecycle changes.
//   - job/follow (stream) — one job's retained output from a byte offset,
//     then its terminal status; the stream ends after the status frame.
//   - job/kill   (unary)  — kill a visible job on a human's behalf.
//
// dsh 0.1.7 moved jobs off session/control; that stream now carries only
// projections.
package jobcontroller

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/jobs"
	gateway "go-harness/host/typert/gateway"
)

// Defaults mirror dsh DEFAULT_OBSERVE_FLUSH_MS / DEFAULT_OBSERVE_MAX_FRAME_BYTES.
const (
	defaultFlushMs       = 100
	defaultMaxFrameBytes = 64 * 1024
)

func init() { loader.Register("job-controller", Plugin()) }

// Controller serves the `job` namespace over the jobs registry.
type Controller struct {
	jobs          jobs.JobRegistry
	flushMs       int
	maxFrameBytes int
}

// Plugin builds the controller and registers the three job/* endpoints.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "job-controller",
		Inject: []string{"typertGateway", jobs.ServiceName},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("job-controller: typertGateway service not available")
			}
			reg, ok := cordis.GetAs[jobs.JobRegistry](ctx, jobs.ServiceName)
			if !ok {
				return fmt.Errorf("job-controller: jobs service not available")
			}
			c := &Controller{jobs: reg, flushMs: defaultFlushMs, maxFrameBytes: defaultMaxFrameBytes}
			c.register(g)
			return nil
		},
	}
}

func (c *Controller) register(g *gateway.Gateway) {
	gateway.RegisterTypedStreamE[jobListReq](g, "job/list", c.serveList)
	gateway.RegisterTypedStreamE[jobFollowReq](g, "job/follow", c.serveFollow)
	gateway.RegisterTyped[jobKillReq](g, "job/kill", c.handleKill)
}

// sessionRef is the registry caller for a session id: visibility is
// decided by AgentRef.ID() alone (own jobs + unowned jobs).
type sessionRef string

func (s sessionRef) ID() string { return string(s) }

// callerFor returns the registry caller for a session id; an empty id
// sees only unowned jobs (dsh JobFollowRequest.sessionId is optional).
func callerFor(sessionID string) jobs.AgentRef {
	if sessionID == "" {
		return nil
	}
	return sessionRef(sessionID)
}

func notFound(sessionID string, jobID string, err error) *gateway.RpcError {
	return gateway.RpcErr("job/not-found", err.Error(), map[string]any{"sessionId": sessionID, "jobId": jobID})
}
