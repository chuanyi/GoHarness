// Wire-shape + type tests for the abstract jobs seam. No concrete
// registry exists yet (Phase B installs jobs-local); the placeholder
// exercises the surface that downstream consumers will rely on.
package jobs_test

import (
	"errors"
	"strings"
	"testing"

	"gocordis/cordis"

	jobs "go-harness/core/jobs"
)

// TestLoaderAndServiceKeysPinned pins the cordis service key + loader
// name so cordis.yml entries and downstream consumers can rely on
// them.
func TestLoaderAndServiceKeysPinned(t *testing.T) {
	if jobs.ServiceName != "jobs" {
		t.Fatalf("ServiceName drift: %q", jobs.ServiceName)
	}
	if jobs.LoaderName != "jobs" {
		t.Fatalf("LoaderName drift: %q", jobs.LoaderName)
	}
}

// TestJobIDBrandConstruction verifies the shape check at construction.
// dsh permits any string; the Go port enforces `<kind>-<ordinal>` so
// mismatched ids surface immediately rather than at registry time.
func TestJobIDBrandConstruction(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
		wantID  jobs.JobID
	}{
		{"subagent-1", false, jobs.JobID("subagent-1")},
		{"bash-42", false, jobs.JobID("bash-42")},
		{"pty-send-100", false, jobs.JobID("pty-send-100")},
		{"subagent_1", true, ""},                          // underscore not in kind regex
		{"subagent-", true, ""},                           // missing ordinal
		{"-1", true, ""},                                  // missing kind
		{"1", true, ""},                                   // missing separator
		{"subagent-1-x", true, ""},                        // ordinal must be digits
		{"subagent-01", false, jobs.JobID("subagent-01")}, // leading zeros allowed
		{"SUBAGENT-1", false, jobs.JobID("SUBAGENT-1")},   // uppercase kind
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, err := jobs.NewJobID(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q; got %q", c.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.wantID {
				t.Fatalf("got %q, want %q", got, c.wantID)
			}
		})
	}
}

// TestAbstractMarkerProvidesPlaceholder: when the abstract plugin's
// Apply runs, the cordis context carries a JobRegistry value (the
// abstractMarker). Every method returns ErrNotImplemented — a
// distinct error from ErrJobNotFound so consumers can branch.
func TestAbstractMarkerProvidesPlaceholder(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(jobs.Plugin(), nil); err != nil {
		t.Fatalf("jobs.Plugin: %v", err)
	}
	v, ok := cordis.GetAs[jobs.JobRegistry](ctx, "jobs")
	if !ok {
		t.Fatal("jobs service not provided")
	}

	id, err := v.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "x"})
	if !errors.Is(err, jobs.ErrNotImplemented) {
		t.Fatalf("Start on placeholder should return ErrNotImplemented; got %v", err)
	}
	if id != "" {
		t.Fatalf("placeholder Start should return empty id; got %q", id)
	}

	if got := v.List(nil); got != nil {
		t.Fatalf("placeholder List should return nil; got %v", got)
	}

	if _, err := v.Get("subagent-1", nil); !errors.Is(err, jobs.ErrNotImplemented) {
		t.Fatalf("placeholder Get should return ErrNotImplemented; got %v", err)
	}

	dispose := v.OnJobDone(func(s jobs.JobSnapshot, o jobs.AgentRef) {})
	if dispose == nil {
		t.Fatal("placeholder OnJobDone should return a non-nil disposer")
	}
	dispose() // must not panic
}

// TestJobStatusConstantsPinned pins the status string literals that
// form the wire contract. Drift here breaks every consumer that
// filters or renders the status field.
func TestJobStatusConstantsPinned(t *testing.T) {
	cases := []struct {
		got, want jobs.JobStatus
	}{
		{jobs.JobStatusRunning, "running"},
		{jobs.JobStatusStopping, "stopping"},
		{jobs.JobStatusCompleted, "completed"},
		{jobs.JobStatusKilled, "killed"},
		{jobs.JobStatusFailed, "failed"},
	}
	for _, c := range cases {
		if c.got != jobs.JobStatus(c.want) {
			t.Fatalf("drift: got %q, want %q", c.got, c.want)
		}
	}
}

// TestJobKindConstantsPinned pins the kind string literals (subset
// for Phase 1; future kinds land later).
func TestJobKindConstantsPinned(t *testing.T) {
	cases := []struct {
		got, want jobs.JobKind
	}{
		{jobs.JobKindSubagent, "subagent"},
		{jobs.JobKindBash, "bash"},
		{jobs.JobKindPtySend, "pty-send"},
	}
	for _, c := range cases {
		if c.got != jobs.JobKind(c.want) {
			t.Fatalf("drift: got %q, want %q", c.got, c.want)
		}
	}
}

// TestJobOutcomeShape documents the JobOutcome wire-shape — the
// zero value should be useful (status zero → running; Detail/Output
// empty strings). Drift would break settlement consumers.
func TestJobOutcomeShape(t *testing.T) {
	o := jobs.JobOutcome{}
	if o.Status != "" {
		t.Fatalf("zero JobOutcome.Status should be empty string; got %q", o.Status)
	}
	if o.Detail != "" || o.Output != "" {
		t.Fatalf("zero JobOutcome should have empty Detail + Output")
	}
	// status round-trip
	o = jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: "boom", Output: "out"}
	if string(o.Status) != "failed" || o.Detail != "boom" || o.Output != "out" {
		t.Fatalf("JobOutcome round-trip broken: %+v", o)
	}
}

// TestErrJobNotFoundStableString: the error message text is part of
// the stable surface (consumers format-wrap it). Drift would change
// the wire-level error text.
func TestErrJobNotFoundStableString(t *testing.T) {
	if !strings.Contains(jobs.ErrJobNotFound.Error(), "job not found") {
		t.Fatalf("ErrJobNotFound message drift: %q", jobs.ErrJobNotFound.Error())
	}
	if !strings.Contains(jobs.ErrNotImplemented.Error(), "no implementation") {
		t.Fatalf("ErrNotImplemented message drift: %q", jobs.ErrNotImplemented.Error())
	}
}

// TestJobHooksZeroValueSensible: a JobHooks value with nil funcs must
// not panic when the registry or callers invoke Done/Cancel. The
// zero value is the documented "no-op producer" shape.
func TestJobHooksZeroValueSensible(t *testing.T) {
	h := jobs.JobHooks{}
	if h.Cancel != nil {
		t.Fatal("zero Cancel should be nil")
	}
	if h.Done != nil {
		t.Fatal("zero Done should be nil")
	}
	if h.ReadOutput != nil {
		t.Fatal("zero ReadOutput should be nil")
	}
}
