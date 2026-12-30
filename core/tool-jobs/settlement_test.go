package tool_jobs

import (
	"context"
	"testing"
	"testing/synctest"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

type settlementOwner struct {
	agent.FollowupAgent
	id, status        string
	followups, steers int
}

func (a *settlementOwner) ID() string                 { return a.id }
func (a *settlementOwner) Status() string             { return a.status }
func (a *settlementOwner) Followup(llm.Message) error { a.followups++; return nil }
func (a *settlementOwner) Steer(llm.Message) error    { a.steers++; return nil }

func TestSettlementDeliveryIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
		defer reg.Dispose()
		defer reg.AttachController("test")()
		plugin := &ToolJobs{jobs: reg, completionDelivery: CompletionWakeup, killedByModel: map[jobs.JobID]bool{}, waitTimeoutMs: 1000, maxWaitTimeoutMs: 1000}
		a := &settlementOwner{id: "A", status: "running"}
		b := &settlementOwner{id: "B", status: "idle"}
		owners := map[string]*settlementOwner{"A": a, "B": b}
		defer reg.OnJobDone(func(s jobs.JobSnapshot, owner jobs.AgentRef) {
			plugin.onJobDone(s, owners[owner.ID()])
		})()
		start := func(owner *settlementOwner, claim *jobs.ForegroundClaim) (jobs.JobID, chan jobs.JobOutcome) {
			done := make(chan jobs.JobOutcome, 1)
			id, err := reg.Start(jobs.JobStart{Owner: owner, Label: "test", Kind: jobs.JobKindBash, Foreground: claim, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: done} }})
			if err != nil {
				t.Fatal(err)
			}
			return id, done
		}
		fg, stop := start(a, new(jobs.ForegroundClaim))
		_, same := start(a, nil)
		claim := new(jobs.ForegroundClaim)
		_, other := start(b, claim)
		if _, err := reg.Kill(fg, a, "stop"); err != nil {
			t.Fatal(err)
		}
		stop <- jobs.JobOutcome{Status: jobs.JobStatusKilled}
		synctest.Wait()
		if a.steers+a.followups != 0 {
			t.Fatal("cancel steered a busy owner")
		}
		if !claim.Promote() {
			t.Fatal("promotion lost")
		}
		same <- jobs.JobOutcome{Status: jobs.JobStatusFailed}
		other <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
		synctest.Wait()
		if a.steers != 1 || b.followups != 1 {
			t.Fatal("missing independent notices")
		}
		a.status = "idle"
		_, early := start(a, new(jobs.ForegroundClaim))
		early <- jobs.JobOutcome{Status: jobs.JobStatusFailed}
		id, done := start(a, nil)
		args := map[string]any{"job_id": string(id)}
		rc := tools.RunContext{AgentID: "A"}
		if _, err := plugin.jobKillTool().Execute(context.Background(), args, rc); err != nil {
			t.Fatal(err)
		}
		done <- jobs.JobOutcome{Status: jobs.JobStatusKilled}
		synctest.Wait()
		id, done = start(a, nil)
		args = map[string]any{"job_id": string(id), "wait": true}
		go func() {
			if _, err := plugin.jobOutputTool().Execute(context.Background(), args, rc); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted, Output: "collected"}
		synctest.Wait()
		snap, err := reg.Get(id, a)
		if err != nil || !snap.Awaited || !snap.Reported {
			t.Fatalf("wait: %+v %v", snap, err)
		}
		if a.followups != 0 || a.steers != 1 || b.followups != 1 || b.steers != 0 {
			t.Fatal("duplicate or misdirected notice")
		}
	})
}
