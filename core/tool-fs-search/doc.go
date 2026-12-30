// Package toolfssearch is the Go port of @deepseek-ai/dsh-tool-fs-search:
// the model-facing ripgrep-backed content search surface.
//
// Two tools are registered on the runtime:
//
//   - glob — pattern + path → list of matching file paths (rg
//     --files-with-matches mode).
//   - grep — pattern + path + include → rg --json line records
//     grouped by file.
//
// Implementation strategy (matches dsh):
//
//   - Ripgrep binary is vendored via go:embed in rgbin/ (per
//     platform, build-tag selected).
//   - At runtime the binary is extracted to a tempdir once per
//     process and invoked via host/subprocess (subprocess.Runtime).
//   - argv always begins with --no-config to defeat RIPGREP_CONFIG_PATH
//     injection (no shell layer; pattern rides as plain argv element).
//   - bounded collection (rawOutputMaxBytes + stderrMaxBytes); lossy
//     stdout surfaces as SEARCH_RAW_OUTPUT_OVERFLOW.
//   - exit-code classification: 0/1 → success (1 = zero matches);
//     2 + stderr regex match → SEARCH_INVALID_PATTERN; 2 else →
//     SEARCH_FAILED; signal/null → SEARCH_FAILED; pre-aborted →
//     SEARCH_ABORTED.
//
// Out of scope (deferred):
//
//   - presentationMeta / card projection (needs ExecutionResult.Meta
//     field; tool-runtime enhancement).
//   - tools/post-execute spill save for over-cap results (spill-policy
//     doesn't expose a per-tool hook today).
//   - sandbox fence for rg (dsh doesn't fence; P1-17 follows).
package toolfssearch
