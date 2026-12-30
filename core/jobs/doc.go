// Package jobs is the Go port of @deepseek-ai/dsh-jobs: the abstract
// background-job registry seam. The package owns the wire-shape types
// (JobID, JobStatus, JobStart, JobHooks, JobSnapshot, JobRead,
// JobOutcome) and the JobRegistry interface. Concrete implementations
// live in `core/jobs-local`; consumers (tool-subagent, tool-jobs,
// future bash / pty-send tool wrappers) go through this interface so
// the registry choice stays a deployment concern.
//
// Three top-level concepts:
//
//   - JobRegistry — the single owner of every running and settled job.
//     Provides start / list / get / read / kill / wait operations plus
//     OnJobDone / OnJobsChanged listener fan-out and AttachController
//     authorization (a controller must attach before Start can succeed;
//     this is the dsh gate that prevents orphan-job callers).
//
//   - JobStart — what a tool passes to Start: kind, label, optional
//     output byte limit, optional owner, and a Run() closure that
//     returns JobHooks (cancel + done + optional readOutput). The
//     registry invokes Run() synchronously to capture the hooks, then
//     spawns its own goroutine that waits on `done` and settles.
//
//   - JobSnapshot / JobRead — the client-visible view of a job, both
//     for the model-facing tools (job_output / job_list / job_kill)
//     and for the session/control stream frame.
package jobs
