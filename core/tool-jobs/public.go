package tool_jobs

import (
	"fmt"
	"strings"

	"go-harness/core/jobs"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "tool-jobs"

// Defaults mirror dsh's tool-jobs Config: 30s wait, 10min cap, wakeup,
// unbounded consecutive wakes (0 = no cap; dsh 0.1.7 leaves
// maxConsecutiveWakes absent by default).
const (
	DefaultWaitTimeoutMs       int64 = 30000
	DefaultMaxWaitTimeoutMs    int64 = 600000
	DefaultMaxConsecutiveWakes int   = 0
)

// CompletionDelivery is how the wakeup notice reaches the owner. dsh
// uses "wakeup" by default (idle owner + budget) and "quiet" for
// chat-only deployments.
type CompletionDelivery string

const (
	CompletionWakeup CompletionDelivery = "wakeup"
	CompletionQuiet  CompletionDelivery = "quiet"
)

// Config is the composition entry (dsh Config).
type Config struct {
	WaitTimeoutMs       int64
	MaxWaitTimeoutMs    int64
	CompletionDelivery  CompletionDelivery
	MaxConsecutiveWakes int
}

// PublicJobSnapshot is the client-visible shape — drops
// ownerSession/reported/outputLimitBytes per dsh.
type PublicJobSnapshot struct {
	ID         jobs.JobID     `json:"id"`
	Kind       jobs.JobKind   `json:"kind"`
	Label      string         `json:"label"`
	Status     jobs.JobStatus `json:"status"`
	Detail     string         `json:"detail,omitempty"`
	StartedAt  int64          `json:"startedAt"`
	FinishedAt int64          `json:"finishedAt,omitempty"`
}

// PublicJobFromSnapshot projects a registry snapshot to the wire shape.
// Detail is the live progress line while running, the terminal reason
// once settled (dsh jobDetail).
func PublicJobFromSnapshot(s jobs.JobSnapshot) PublicJobSnapshot {
	detail := s.Detail
	if s.Progress != "" {
		detail = s.Progress
	}
	out := PublicJobSnapshot{
		ID:         s.ID,
		Kind:       s.Kind,
		Label:      s.Label,
		Status:     s.Status,
		Detail:     detail,
		StartedAt:  s.StartedAt,
		FinishedAt: s.FinishedAt,
	}
	return out
}

// StatusLine renders the `[status: ...]` footer used by both the
// `job_output` render and the completion notice. dsh verbatim for
// the `[status: ...]` shape (consumers grep for the bracketed
// prefix).
func StatusLine(s PublicJobSnapshot) string {
	if s.Detail != "" {
		return fmt.Sprintf("[status: %s, %s]", s.Status, s.Detail)
	}
	return fmt.Sprintf("[status: %s]", s.Status)
}

// JobsListText renders the model-facing list. Each row is
// `<id> [<kind>] <status> — <label>`; the empty case returns the
// dsh verbatim `(no background jobs)`.
func JobsListText(rows []PublicJobSnapshot) string {
	if len(rows) == 0 {
		return "(no background jobs)"
	}
	var b strings.Builder
	for i, r := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s [%s] %s — %s", r.ID, r.Kind, r.Status, r.Label)
	}
	return b.String()
}

// JobOutputBodyText renders the `job_output` body (dsh render): the
// delta, or `(no new output)`, then the status line on its own line.
func JobOutputBodyText(text string, snap PublicJobSnapshot) string {
	body := text
	if body == "" {
		body = "(no new output)"
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + StatusLine(snap)
}

// CompletionSummary is the one-line account of a settled job for the
// notice's collapsed row (dsh completionSummary).
func CompletionSummary(s PublicJobSnapshot) string {
	line := fmt.Sprintf("%s %s %s", s.Kind, s.Label, StatusLine(s))
	if r := []rune(line); len(r) > 200 {
		line = string(r[:199]) + "…"
	}
	return line
}

// CompletionNotice is the model-facing completion notice (dsh
// fitCompletionNotice), bounded by the producer's outputLimitBytes.
func CompletionNotice(s PublicJobSnapshot, outputLimitBytes int64) string {
	prefix := fmt.Sprintf("background job %s", s.ID)
	complete := fmt.Sprintf("%s (%s: %s) finished %s. Read its output with job_output.", prefix, s.Kind, s.Label, StatusLine(s))
	if outputLimitBytes <= 0 || int64(len(complete)) <= outputLimitBytes {
		return complete
	}
	return prefix + "\nDone; job_output."
}
