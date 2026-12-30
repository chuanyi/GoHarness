// Package subagentmodelselection is the Go port of
// @deepseek-ai/dsh-tool-subagent's model-selection seam: the user opt-in
// for letting the model pick one exact provider/model route when delegating
// to a subagent.
//
// What this package owns:
//
//   - Pure algorithmic primitives in model_selection.go (route-key identity,
//     request/config merge, allowed-route enforcement, configured-selection
//     detection).
//   - The settings service in settings.go (ctx.subagentModelSelection) that
//     owns the `subagent-model-selection` namespace — `enabled` plus an
//     exact list of `allowedModels` routes.
//   - The session projection unit in state.go (`subagentModelSelectionPolicy`)
//     that records a Session's captured policy once, so child Sessions can
//     inherit it.
//
// What this package deliberately does NOT own:
//
//   - The tool-subagent execute-path integration (Phase B). tool-subagent
//     reads `ctx.subagentModelSelection.current()` when each top-level
//     Session is composed, then merges the model-facing route fields over
//     its configured defaults. The merge helper
//     `RequestedAgentOptions` and the policy enforcer
//     `AssertAllowedModelSelection` are exposed here precisely so the
//     tool can call them without taking a dependency on settings UI shape.
//   - Live LLM-route preflight. dsh's `preflightChildLlmRoute` calls
//     `ctx.llm.resolveCallConfig(...)` to validate the route against the
//     adapter catalog. go-harness's `LlmRuntime` (P1 stage) does not yet
//     expose that seam — Phase B will wire it.
//
// Wire boundary:
//
//   - Settings namespace: `subagent-model-selection` (exposed automatically
//     by the existing settings Typert endpoint once this plugin mounts).
//   - Cordis service key: `subagentModelSelection`.
//   - Session event: `subagent/model-selection-policy`.
//   - Session projection key: `subagentModelSelectionPolicy`.
package subagentmodelselection
