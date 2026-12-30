package workspacecontroller

import (
	"fmt"
	"strings"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/core/schedule"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

// Archive admission (dsh 0.1.7 workspace/session-activity +
// workspace/session-stop). dsh asks a waterfall of providers what still
// runs for a Session before hiding it — its own turn (agent registry), its
// running subagent descendants (subagent runtime), the background jobs it
// owns (job registry), and its active schedules — and refuses the archive
// with `workspace/session-active` unless the caller passed `stopActivity`,
// in which case the archive is written first and every provider stops its
// family through the same cancel paths the user's own stop actions use.
// go-harness has no cross-package waterfall event, so the families are
// answered here from the services resolved at call time.

// sessionActivityItem is one active item of a family with identity (dsh
// SessionActivityItem).
type sessionActivityItem struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// sessionActivity is one reason a Session counts as active (dsh
// SessionActivity).
type sessionActivity struct {
	Kind  string                `json:"kind"`
	Items []sessionActivityItem `json:"items,omitempty"`
}

type sessionRef string

func (s sessionRef) ID() string { return string(s) }

func (c *Controller) agents() *agent.AgentRegistry {
	reg, _ := cordis.GetAs[*agent.AgentRegistry](c.ctx, "agents")
	return reg
}

// scheduleActivity is the Host schedule service's archive-admission face
// (core/schedule.Service): its active tasks for a Session, and their
// deletion when the Session is archived with its work.
type scheduleActivity interface {
	ActiveFor(sessionID string) []schedule.SessionActivityItem
	StopSession(sessionID string) error
}

func (c *Controller) schedules() scheduleActivity {
	s, _ := cordis.GetAs[scheduleActivity](c.ctx, schedule.ServiceName)
	return s
}

func (c *Controller) jobRegistry() jobs.JobRegistry {
	reg, _ := cordis.GetAs[jobs.JobRegistry](c.ctx, jobs.ServiceName)
	return reg
}

// sessionActivityOf answers every family in dsh provider order.
func (c *Controller) sessionActivityOf(sessionID string) []sessionActivity {
	var out []sessionActivity
	if agents := c.agents(); agents != nil {
		if a, ok := agents.Get(sessionID); ok && a.Status() == "running" {
			out = append(out, sessionActivity{Kind: "turn"})
		}
		if running := runningDescendants(agents, sessionID); len(running) > 0 {
			items := make([]sessionActivityItem, 0, len(running))
			for _, child := range running {
				items = append(items, sessionActivityItem{ID: child.ID()})
			}
			out = append(out, sessionActivity{Kind: "subagent", Items: items})
		}
	}
	if running := c.runningJobs(sessionID); len(running) > 0 {
		items := make([]sessionActivityItem, 0, len(running))
		for _, j := range running {
			items = append(items, sessionActivityItem{ID: string(j.ID), Label: j.Label})
		}
		out = append(out, sessionActivity{Kind: "job", Items: items})
	}
	// Host tasks outlive their Session's Agent: an idle Session whose
	// reminders are still armed refuses the archive (dsh schedule).
	if s := c.schedules(); s != nil {
		if active := s.ActiveFor(sessionID); len(active) > 0 {
			items := make([]sessionActivityItem, 0, len(active))
			for _, a := range active {
				items = append(items, sessionActivityItem{ID: a.ID, Label: a.Label})
			}
			out = append(out, sessionActivity{Kind: "schedule", Items: items})
		}
	}
	return out
}

// stopSessionActivity asks every family to stop (dsh
// workspace/session-stop): the turn is canceled like the user's stop but
// without keeping queued input, running subagent descendants are
// canceled as their parent would, and owned jobs are killed. Nothing is
// awaited to settlement.
func (c *Controller) stopSessionActivity(sessionID string) {
	logger := c.ctx.Logger()
	if agents := c.agents(); agents != nil {
		if a, ok := agents.Get(sessionID); ok && a.Status() == "running" {
			if err := a.CancelWithCause(agent.AgentCancelCause{Kind: "user"}); err != nil {
				logger.Warn("workspace: stopping the turn of an archived session failed", "session", sessionID, "error", err)
			}
		}
		for _, child := range runningDescendants(agents, sessionID) {
			if err := child.CancelWithCause(agent.AgentCancelCause{Kind: "parent"}); err != nil {
				logger.Warn("subagent: canceling a child of an archived session failed", "child", child.ID(), "error", err)
			}
		}
	}
	if s := c.schedules(); s != nil {
		if err := s.StopSession(sessionID); err != nil {
			logger.Warn("schedule: deleting the tasks of an archived session failed", "session", sessionID, "error", err)
		}
	}
	if reg := c.jobRegistry(); reg != nil {
		for _, j := range c.runningJobs(sessionID) {
			if _, err := reg.Kill(j.ID, sessionRef(sessionID), "session archived"); err != nil {
				logger.Warn("jobs: killing a job of an archived session failed", "job", string(j.ID), "error", err)
			}
		}
	}
}

// runningJobs lists the unsettled jobs the Session owns (unowned jobs in
// the same listing belong to nobody).
func (c *Controller) runningJobs(sessionID string) []jobs.JobSnapshot {
	reg := c.jobRegistry()
	if reg == nil {
		return nil
	}
	var out []jobs.JobSnapshot
	for _, j := range reg.List(sessionRef(sessionID)) {
		if j.OwnerSession == sessionID && (j.Status == jobs.JobStatusRunning || j.Status == jobs.JobStatusStopping) {
			out = append(out, j)
		}
	}
	return out
}

// runningDescendants returns the live subagent descendants inside a turn,
// by durable lineage (header parentSession + origin "subagent"), at any
// depth; a fork shares the lineage field without the origin and is an
// independent conversation (dsh runningDescendants).
func runningDescendants(agents *agent.AgentRegistry, rootID string) []agent.Agent {
	childrenOf := map[string][]agent.Agent{}
	for _, a := range agents.List() {
		sess := a.Session()
		if sess == nil {
			continue
		}
		h := sess.Header()
		if h.ParentSession == "" || h.Origin != "subagent" {
			continue
		}
		childrenOf[h.ParentSession] = append(childrenOf[h.ParentSession], a)
	}
	var running []agent.Agent
	pending := []string{rootID}
	visited := map[string]bool{}
	for len(pending) > 0 {
		parent := pending[0]
		pending = pending[1:]
		if visited[parent] {
			continue
		}
		visited[parent] = true
		for _, child := range childrenOf[parent] {
			if child.Status() == "running" {
				running = append(running, child)
			}
			pending = append(pending, child.ID())
		}
	}
	return running
}

// sessionKnown reports whether a session is live or persisted (dsh
// WorkspaceRegistry.sessionKnown). A composition with neither a session
// store nor persistence cannot answer, and does not refuse.
func (c *Controller) sessionKnown(sessionID string) bool {
	store, hasStore := cordis.GetAs[*session.Store](c.ctx, "sessions")
	if hasStore {
		if _, ok := store.Get(sessionID); ok {
			return true
		}
	}
	st, hasPersistence := cordis.GetAs[*persistence.Store](c.ctx, "sessionPersistence")
	if hasPersistence {
		if _, err := st.ReadHeader(sessionID); err == nil {
			return true
		}
	}
	return !hasStore && !hasPersistence
}

// activeSessionMessage is the dsh WorkspaceActiveSessionError text.
func activeSessionMessage(sessionID string, activity []sessionActivity) string {
	kinds := make([]string, 0, len(activity))
	for _, a := range activity {
		kinds = append(kinds, a.Kind)
	}
	return fmt.Sprintf("cannot archive session '%s': the session is active (%s)", sessionID, strings.Join(kinds, ", "))
}

// installArchivedSessionGate rejects every model step of an archived
// Session or of a subagent descendant of one (dsh archived-session-gate):
// a late waking delivery — a subagent settlement, a job completion notice,
// a queued follow-up — ends as a `blocked` turn without a request;
// unarchiving lifts the gate for the whole lineage.
func (c *Controller) installArchivedSessionGate() {
	dispose, err := cordis.OnWaterfall(c.ctx, agent.PreStepEvent, func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
		if req != nil && req.Agent != nil && c.underArchivedSession(req.Agent) {
			return nil, agent.ErrStepBlocked
		}
		return next()
	})
	if err != nil {
		c.ctx.Logger().Warn("workspace-controller: archived-session gate not installed", "error", err)
		return
	}
	_ = c.ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
}

// underArchivedSession reports whether the agent's Session, or a Session
// above it in its subagent lineage, is archived. Lineage follows the
// durable header through subagent-origin Sessions only: a fork of an
// archived Session is an independent conversation.
func (c *Controller) underArchivedSession(a agent.Agent) bool {
	sess := a.Session()
	if sess == nil {
		return false
	}
	c.mu.Lock()
	c.loadWorkspaces()
	archived := map[string]bool{}
	for _, id := range c.wsState.Archived {
		archived[id] = true
	}
	c.mu.Unlock()
	if len(archived) == 0 {
		return false
	}
	store, _ := cordis.GetAs[*session.Store](c.ctx, "sessions")
	h := sess.Header()
	visited := map[string]bool{}
	for !visited[h.ID] {
		if archived[h.ID] {
			return true
		}
		visited[h.ID] = true
		if h.Origin != "subagent" || h.ParentSession == "" {
			return false
		}
		if store == nil {
			return archived[h.ParentSession]
		}
		parent, ok := store.Get(h.ParentSession)
		if !ok {
			return archived[h.ParentSession]
		}
		h = parent.Header()
	}
	return false
}
