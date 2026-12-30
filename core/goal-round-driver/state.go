package goalrounddriver

import (
	"sync"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/llm/llm"
)

// RoundPhase is one lifecycle stage of a queued round attempt (dsh
// RoundAttempt.phase). The driver advances it as the message moves
// through the agent's inbox / claim / admit pipeline.
type RoundPhase int

const (
	// PhaseQueued — the driver wrote the message to the inbox (Followup
	// succeeded). The message is awaiting claim.
	PhaseQueued RoundPhase = iota
	// PhaseClaimed — the loop drained the inbox at turn start; the message
	// is now bound to a specific step awaiting pre-step admission.
	PhaseClaimed
	// PhaseAdmitted — the message was committed to the session log
	// (user/message event written); this is the terminal round stage.
	PhaseAdmitted
)

// String renders the phase for diagnostic dumps.
func (p RoundPhase) String() string {
	switch p {
	case PhaseQueued:
		return "queued"
	case PhaseClaimed:
		return "claimed"
	case PhaseAdmitted:
		return "admitted"
	}
	return "unknown"
}

// RoundIdentity is the (goalId, revision, round) triple the driver
// reserves before queuing a continuation. The fence rejects any
// pre-step claim whose source does not match the reservation bit-for-bit.
type RoundIdentity struct {
	GoalID   goal.GoalId
	Revision int
	Round    int
}

// RoundAttempt is one queued/claimed/admitted round message retained
// until the agent quiesces (dsh RoundAttempt).
type RoundAttempt struct {
	RoundIdentity
	MessageID string
	Content   []llm.ContentBlock
	Phase     RoundPhase
	// Canceled is set when the message was dropped by a downstream
	// handler (pre-step fence reject, restoreClaimed, etc.) — the
	// driver aborts the reservation and pauses the goal on the next
	// quiescence so the user gets a stable "canceled" phase.
	Cancelled bool //nolint:misspell
	// Stale is set when the reservation no longer matches the live
	// goal state (revision moved, goal was paused, a competing prompt
	// entered the inbox). The driver still tries to fence the message
	// once; a stale rejection aborts the reservation cleanly.
	Stale bool
}

// DriverState is the per-agent process-local scheduling state (dsh
// DriverState). It is NOT persisted; agent/session-start resets attempt /
// competingQueued / needsCheckpoint; agent/disposed clears the entry.
type DriverState struct {
	Agent           agent.Agent
	Attempt         *RoundAttempt
	CompetingQueued bool // a non-goal prompt is sitting in nextTurn
	NeedsCheckpoint bool // a goal/change just landed; flush session before next drive
	Requested       bool // requestDrive coalesces onto this
	Stopping        bool // plugin teardown in progress
}

// StateMap is the per-agent state cache. The map is private; the
// plugin is the only writer.
type StateMap struct {
	mu sync.Mutex
	m  map[string]*DriverState
}

// NewStateMap builds an empty state cache.
func NewStateMap() *StateMap {
	return &StateMap{m: map[string]*DriverState{}}
}

// GetOrCreate returns the state for an agent by session id, lazy-
// creating an empty entry on first access. The agent argument is
// stored on the entry; callers that already have the state cached
// should use Get instead. Returns nil for an empty session id.
func (s *StateMap) GetOrCreate(sessionID string, a agent.Agent) *DriverState {
	if sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.m[sessionID]; ok {
		// Refresh the agent pointer (Agent instances are recreated on
		// resume; the state outlives the previous Agent).
		if a != nil {
			existing.Agent = a
		}
		return existing
	}
	st := &DriverState{Agent: a}
	s.m[sessionID] = st
	return st
}

// Get returns the state by session id (or nil if absent).
func (s *StateMap) Get(sessionID string) *DriverState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[sessionID]
}

// Drop forgets the state for one session id (e.g. agent/disposed).
func (s *StateMap) Drop(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sessionID)
}

// Reset clears the attempt / competingQueued / needsCheckpoint fields
// (agent/session-start semantics — dsh discards hidden automatic
// authority on every session-start edge).
func (st *DriverState) Reset() {
	st.Attempt = nil
	st.CompetingQueued = false
	st.NeedsCheckpoint = false
}

// MarkQueued records a freshly queued attempt.
func (st *DriverState) MarkQueued(att *RoundAttempt) {
	st.Attempt = att
	att.Phase = PhaseQueued
}

// MarkClaimed advances the attempt to PhaseClaimed when the loop
// drained the inbox at turn start.
func (st *DriverState) MarkClaimed(messageID string) {
	if st.Attempt != nil && st.Attempt.MessageID == messageID {
		st.Attempt.Phase = PhaseClaimed
	}
}

// MarkAdmitted advances to PhaseAdmitted when the session log confirms
// the user/message event. The attempt is then retired.
func (st *DriverState) MarkAdmitted(messageID string) bool {
	if st.Attempt != nil && st.Attempt.MessageID == messageID {
		st.Attempt.Phase = PhaseAdmitted
		return true
	}
	return false
}

// MarkStale tags the attempt as no longer matching the live goal state.
// Called from agent/inbox/inserted when a non-goal prompt lands in
// nextTurn before the driver can fence.
func (st *DriverState) MarkStale() {
	if st.Attempt != nil {
		st.Attempt.Stale = true
	}
}

// MarkCancelled tags the attempt as dropped by a downstream handler.
func (st *DriverState) MarkCancelled(messageID string) {
	if st.Attempt != nil && st.Attempt.MessageID == messageID {
		st.Attempt.Cancelled = true //nolint:misspell
	}
}

// IsLive reports whether this attempt still has a chance of being
// admitted (PhaseQueued or PhaseClaimed, not stale, not canceled).
func (st *DriverState) IsLive() bool {
	if st.Attempt == nil {
		return false
	}
	if st.Attempt.Stale || st.Attempt.Cancelled { //nolint:misspell
		return false
	}
	return st.Attempt.Phase == PhaseQueued || st.Attempt.Phase == PhaseClaimed
}
