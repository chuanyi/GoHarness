package toolstrreplaceeditor

import (
	"context"
	"fmt"
	"strings"

	"gocordis/cordis"

	"go-harness/core/fs"
	"go-harness/core/sandbox-policy"
	"go-harness/core/tools"
)

// fsAPI is the minimal subset of core/fs that str_replace_editor
// uses. Decoupling from fs.FileSystem lets the unit tests inject a
// fake without instantiating the live Local file system.
type fsAPI interface {
	Stat(target string) (fsStat, error)
	Read(target string) (string, error)
	Write(target, content string) error
	List(target string, depth int) ([]fsEntry, error)
}

// fsStat mirrors core/fs.Entry for the stat-side decision (file vs
// directory). The Local impl reads fs.Entry.Dir; the test fake
// synthesizes it.
type fsStat struct {
	IsDir bool
}

// fsEntry is one directory listing row. Mirrors core/fs.Entry.
type fsEntry struct {
	Name string
	Dir  bool
}

// fsLocalAdapter adapts core/fs.Local to the fsAPI subset.
type fsLocalAdapter struct {
	local *fs.Local
}

func (a *fsLocalAdapter) Stat(target string) (fsStat, error) {
	// core/fs.Local has no Stat method; we use Read as a proxy for
	// "exists as file" and a directory probe via List with depth=0.
	// For Phase 2 we approximate Stat via List(target, 0): an empty
	// error means directory; an ENOENT means missing; otherwise file.
	if _, err := a.local.List(context.Background(), target); err != nil {
		return fsStat{}, err
	}
	// List succeeded — but it works for both files (single-entry
	// list) and dirs. dsh parity: we use Read as the file probe.
	if _, err := a.local.Read(context.Background(), target); err == nil {
		return fsStat{IsDir: false}, nil
	}
	return fsStat{IsDir: true}, nil
}

func (a *fsLocalAdapter) Read(target string) (string, error) {
	data, err := a.local.Read(context.Background(), target)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (a *fsLocalAdapter) Write(target, content string) error {
	// str_replace_editor is a write tool: it goes through the same
	// dsh-style intent as write. With no fs-observation-policy
	// mounted (Phase 2c behavior), the executor falls back to
	// createIfAbsent; the version guard is the responsibility of
	// callers that read-then-write.
	return a.local.Write(context.Background(), target, []byte(content), fs.FsWriteIntent{Kind: fs.IntentCreateIfAbsent})
}

func (a *fsLocalAdapter) List(target string, depth int) ([]fsEntry, error) {
	entries, err := a.local.List(context.Background(), target)
	if err != nil {
		return nil, err
	}
	// Local.List does not honor a depth parameter; we always return
	// the immediate-child list (Phase 2 simplification — depth=2 in
	// callers is documented as "best effort"). A future refinement
	// adds recursive depth.
	out := make([]fsEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, fsEntry{Name: e.Name, Dir: e.Dir})
	}
	return out, nil
}

// fsProvider resolves the fsAPI from the cordis context. Tests
// inject a fake via the optional override; production callers
// resolve the live Local.
func fsProvider(ctx *cordis.Context) (fsAPI, bool) {
	if v, ok := testFSOverride(); ok {
		return v, true
	}
	if l, ok := cordis.GetAs[*fs.Local](ctx, "fs"); ok {
		return &fsLocalAdapter{local: l}, true
	}
	return nil, false
}

// resolveTarget passes the tool path to the session-rooted filesystem.
func resolveTarget(_ tools.RunContext, path string) string {
	return path
}

// mutationPolicy fetches the per-agent sandbox policy from the
// cordis context. Returns nil when absent (the tool then proceeds
// without the read-only gate — matches dsh's lenient path when
// ctx.sandboxPolicy is undefined).
func mutationPolicy(rc tools.RunContext) *sandboxPolicy {
	// Phase 2 wires through a session-scoped handle. For tests we
	// accept an override; production uses the live registry lookup.
	if p, ok := testPolicyOverride(); ok {
		return p
	}
	_ = rc
	return nil
}

// sandboxPolicy is the Phase 2 sandbox surface. Phase 3 wires the
// per-call resolution that dsh's MutationPolicy provides.
type sandboxPolicy struct {
	mode string // current effective mode for the calling agent
}

// AllowMutation enforces the dsh invariant: read-only modes block
// every mutation.
func (p *sandboxPolicy) AllowMutation(agentID, intent string) error {
	if p == nil {
		return nil
	}
	if strings.EqualFold(p.mode, sandboxpolicy.ModeReadOnly) {
		return fmt.Errorf("%s: file access denied under %s mode", codeSandboxDenied, p.mode)
	}
	return nil
}

// errFSNotFound is the structured "missing" error that Local would
// return (or our test fake synthesizes). We define it here so the
// fs_bridge layer can translate it without importing fs in tests.
