// Package fs is the Go port of @deepseek-ai/dsh-fs + dsh-fs-local +
// dsh-tool-fs + dsh-tool-str-replace-editor (Phase 2c consolidation;
// v0.1.5-rc.2 parity additions across the package). The files in
// this package split the responsibilities:
//
//   - types.go — dsh-parity types (FsTarget / FsVersion / FsInfo /
//     FsPathInfo / FsObservation / FsWriteIntent / FsDirEntry /
//     FsError) + the error-code constants;
//   - events.go — the fs/write-intent (waterfall), fs/edit-intent
//     (waterfall), and fs/observed (emit) cordis events and their
//     payload shapes;
//   - local.go — the FileSystem interface (dsh parity, including
//     Stat / ReadBytes / ReadByteRange / StreamText / Contains /
//     Resolve / ProcessPath / ProcessPathFromHostPath / FileURL)
//     and the workspace-rooted Local implementation with dsh
//     createIfAbsent / replaceIfVersion semantics on Write;
//   - plugin.go — the cordis Plugin that mounts the fs service and
//     registers read / write / edit / list_dir on the
//     tool runtime. Write / Edit also drive the fs-observation-policy
//     waterfall (no listener ⇒ createIfAbsent fallback).
//
// The init() that wires the plugin into the gocordis loader lives
// in plugin.go; this file exists so the package retains its name.
package fs
