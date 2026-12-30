// Package tool_jobs is the Go port of @deepseek-ai/dsh-tool-jobs: the
// model-facing surface for the background-jobs registry.
//
// Three tools expose the registry to the model:
//
//   - job_output — read a job's snapshot + (terminal) output. When
//     `wait: true`, blocks until settlement or timeout.
//   - job_list   — list every visible job snapshot for the caller.
//   - job_kill   — request cancellation; returns the post-cancel
//     snapshot (or the existing snapshot for an already-finished
//     job).
//
// In addition to the three tools, the package:
//
//   - attaches "tool-jobs" to the registry's controller list (the
//     gate every Start call checks).
//   - registers a system-prompt section `tool:jobs` so the model
//     knows the surface.
//   - listens for terminal settlements and delivers a wakeup notice
//     to the owning agent when idle, falling back to inbox inject
//     when the agent is mid-turn.
//
// dsh notes 2026-07-22-tool-jobs and 2026-08-15-product-subagent-noninteractive-permissions
// are the upstream rationale. The Go port preserves the wire shape
// (PublicJobSnapshot, statusLine, the three tool JSON Schemas) and
// the dsh verbatim error messages where consumers depend on them.
package tool_jobs
