package tool_jobs

import (
	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/llm/llm"
)

// SourceToolJobs is the message source kind of a completion notice
// (dsh MessageSourceMap['tool-jobs'], form 'notice').
const SourceToolJobs = "tool-jobs"

// onJobDone delivers one settlement the model has not already collected
// to the owning agent (dsh tool-jobs events.subscribe 'settled'):
//
//   - Skip settlements the model already received: its own job_kill,
//     a live Wait that the settlement released (`awaited`), or a
//     foreground claim or terminal Read (Reported).
//   - Skip teardown settlements (no reader left) and unowned jobs.
//   - An idle owner under `wakeup` delivery is woken with a followup
//     turn (bounded by maxConsecutiveWakes when set); otherwise the
//     notice is steered into the owner's next step (a busy owner claims
//     it at its next step boundary; an idle one under `quiet` or past
//     the wake budget gets it recorded without a wake).
func (t *ToolJobs) onJobDone(snap jobs.JobSnapshot, owner jobs.AgentRef) {
	t.mu.Lock()
	killedByModel := t.killedByModel[snap.ID]
	delete(t.killedByModel, snap.ID)
	t.mu.Unlock()
	if killedByModel || snap.Awaited || snap.Reported || snap.SettleCause == "teardown" {
		return
	}
	if snap.OwnerSession == "" {
		return
	}
	if snap.Status == jobs.JobStatusRunning || snap.Status == jobs.JobStatusStopping {
		return
	}
	// The destination is the agent registered for the owner session now
	// (dsh ctx.get('agents')?.get(owner)), resolved at delivery time: the
	// registry's own owner reference may be id-only.
	live, ok := owner.(agent.Agent)
	if t.ctx != nil {
		if reg, found := cordis.GetAs[*agent.AgentRegistry](t.ctx, "agents"); found {
			live, ok = reg.Get(snap.OwnerSession)
		}
	}
	if !ok || live == nil {
		return
	}
	pub := PublicJobFromSnapshot(snap)
	msg := llm.NewMessage(llm.RoleUser,
		[]llm.ContentBlock{llm.NewTextBlock(CompletionNotice(pub, snap.OutputLimitBytes))},
		llm.Source{Kind: SourceToolJobs, Form: llm.SourceFormNotice, Summary: CompletionSummary(pub)})

	if t.completionDelivery == CompletionWakeup && live.Status() == "idle" {
		if t.maxConsecutiveWakes <= 0 {
			_ = live.Followup(msg)
			return
		}
		t.mu.Lock()
		spent := t.spentWakes[snap.OwnerSession]
		if spent < t.maxConsecutiveWakes {
			t.spentWakes[snap.OwnerSession] = spent + 1
			t.mu.Unlock()
			_ = live.Followup(msg)
			return
		}
		t.mu.Unlock()
	}
	if fa, ok := live.(agent.FollowupAgent); ok {
		if live.Status() == "idle" {
			// quiet delivery / exhausted budget: record without a wake.
			_ = fa.Inject(msg)
			return
		}
		_ = fa.Steer(msg)
		return
	}
	_ = live.Followup(msg)
}
