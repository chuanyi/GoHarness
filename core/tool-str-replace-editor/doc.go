// Package toolstrreplaceeditor is the Go port of
// @deepseek-ai/dsh-tool-str-replace-editor: the multi-command
// str_replace_editor tool. One tool with four model-visible commands:
//
//   - view: number-line view of a file or two-level directory listing.
//     Optional view_range [start, end] (1-based, -1 means to EOF).
//   - create: write file_text to a new file; refuses to overwrite.
//   - str_replace: replace the unique occurrence of old_str with
//     new_str. 0 → FS_EDIT_NOT_FOUND; >1 → FS_AMBIGUOUS_EDIT
//     (reports line numbers).
//   - insert: splice new_str after the zero-based insert_line index
//     of an existing file.
//
// All commands route through core/fs (Local) for path resolution,
// read, write — and consult the sandbox policy via MutationPolicy
// for per-call read-only gating. Sandbox denials are rewritten as
// `[sandbox: file access denied under <mode> mode]` markers in the
// response value's `error` field (dsh parity).
//
// Note: dsh 0.1.7 composes tool-fs (core/fs read / write / edit) as the
// default file tools; this package is the alternative str_replace_editor
// surface for compositions that mount it.
package toolstrreplaceeditor
