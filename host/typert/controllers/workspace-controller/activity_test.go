package workspacecontroller_test

import (
	"encoding/json"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/jobs"
	jobslocal "go-harness/core/jobs-local"
	"go-harness/core/schedule"
	"go-harness/core/session"
	"go-harness/core/storage"
	workspacecontroller "go-harness/host/typert/controllers/workspace-controller"
	gateway "go-harness/host/typert/gateway"
)

type ownerRef string

func (o ownerRef) ID() string { return string(o) }

// TestArchiveSession_ActivityAdmission: dsh 0.1.7 archive admission — an
// unknown session is session/not-found; a session owning a running job is
// refused as workspace/session-active naming the job, with nothing written;
// stopActivity archives it and kills the job with "session archived".
func TestArchiveSession_ActivityAdmission(t *testing.T) {
	ctx := cordis.New()
	t.Cleanup(func() { _ = ctx.Dispose() })
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("storage", storage.NewStore(t.TempDir()), nil); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatal(err)
	}
	store.Prepare("sess-busy", session.PrepareOptions{})
	reg := jobslocal.NewLocalRegistry(nil, nil, jobslocal.Config{})
	t.Cleanup(reg.AttachController("test"))
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan jobs.JobOutcome, 1)
	jobID, err := reg.Start(jobs.JobStart{
		Kind: jobs.JobKindBash, Label: "sleep 100", Owner: ownerRef("sess-busy"),
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: done, Cancel: func(string) { done <- jobs.JobOutcome{Status: jobs.JobStatusKilled} }}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := workspacecontroller.Plugin().Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}

	if _, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "nope"}); rpcErr == nil || rpcErr.Code != "session/not-found" {
		t.Fatalf("unknown session = %+v", rpcErr)
	}

	_, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "sess-busy"})
	if rpcErr == nil || rpcErr.Code != "workspace/session-active" {
		t.Fatalf("busy session = %+v", rpcErr)
	}
	var details struct {
		Activity []struct {
			Kind  string `json:"kind"`
			Items []struct {
				ID    string `json:"id"`
				Label string `json:"label"`
			} `json:"items"`
		} `json:"activity"`
	}
	_ = json.Unmarshal(rpcErr.Details, &details)
	if len(details.Activity) != 1 || details.Activity[0].Kind != "job" || details.Activity[0].Items[0].ID != string(jobID) ||
		details.Activity[0].Items[0].Label != "sleep 100" {
		t.Fatalf("activity = %+v", details.Activity)
	}
	if listed, _ := call(t, gw, "workspace.list", map[string]any{}); json.Valid(listed) {
		var l ListResult
		_ = json.Unmarshal(listed, &l)
		if len(l.ArchivedSessionIDs) != 0 {
			t.Fatalf("refused archive wrote %v", l.ArchivedSessionIDs)
		}
	}

	val, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "sess-busy", "stopActivity": true})
	if rpcErr != nil {
		t.Fatalf("stopActivity archive: %+v", rpcErr)
	}
	var out ArchiveResult
	_ = json.Unmarshal(val, &out)
	if len(out.ArchivedSessionIDs) != 1 {
		t.Fatalf("archived = %v", out.ArchivedSessionIDs)
	}
	snap, _ := reg.Wait(jobID, &jobs.WaitOption{TimeoutMs: 2000}, ownerRef("sess-busy"))
	if snap.Status != jobs.JobStatusKilled || snap.Detail != "session archived" {
		t.Fatalf("job after archive = %+v", snap)
	}
}

type fakeSchedules struct{ stopped []string }

func (f *fakeSchedules) ActiveFor(sessionID string) []schedule.SessionActivityItem {
	if sessionID != "sess-sched" || len(f.stopped) > 0 {
		return nil
	}
	return []schedule.SessionActivityItem{{ID: "schedule-1", Label: "Water"}}
}

func (f *fakeSchedules) StopSession(sessionID string) error {
	f.stopped = append(f.stopped, sessionID)
	return nil
}

// TestArchiveSession_ScheduleFamily: armed Host reminders make an idle
// Session active; stopActivity deletes them (dsh schedule admission).
func TestArchiveSession_ScheduleFamily(t *testing.T) {
	ctx := cordis.New()
	t.Cleanup(func() { _ = ctx.Dispose() })
	gw := gateway.NewForTest(ctx)
	_, _ = ctx.Provide("typertGateway", gw, nil)
	_, _ = ctx.Provide("storage", storage.NewStore(t.TempDir()), nil)
	fake := &fakeSchedules{}
	if _, err := ctx.Provide(schedule.ServiceName, fake, nil); err != nil {
		t.Fatal(err)
	}
	if err := workspacecontroller.Plugin().Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "sess-sched"})
	if rpcErr == nil || rpcErr.Code != "workspace/session-active" || !json.Valid(rpcErr.Details) ||
		!strings.Contains(string(rpcErr.Details), `"kind":"schedule"`) || !strings.Contains(string(rpcErr.Details), `"label":"Water"`) {
		t.Fatalf("schedule activity = %+v", rpcErr)
	}
	if _, rpcErr := call(t, gw, "workspace.archiveSession", map[string]any{"sessionId": "sess-sched", "stopActivity": true}); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(fake.stopped) != 1 {
		t.Fatalf("stopActivity must delete the session's tasks: %v", fake.stopped)
	}
}
