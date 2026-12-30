// SnapshotDir is the Phase C.1 fixture writer/reader. It maps directly to
// dsh packages/test-support/session-snapshot's per-scenario directory
// (snapshot.yml + session.v1.jsonl + stdout.expected.jsonl +
// system-prompt.expected.md + tool-schemas.expected.json +
// replay.override.json) — see docs/testing.md §3.2.
//
// # Layout (one dir per scenario)
//
//	snapshots/
//	├── session-cancel/
//	│   ├── snapshot.yml
//	│   ├── session.v1.jsonl
//	│   ├── stdout.expected.jsonl
//	│   ├── system-prompt.expected.md
//	│   ├── tool-schemas.expected.json
//	│   └── replay.override.json         (optional)
//	└── ...
//
// snapshot.yml is the scenario manifest (recorded | authored, hasModelTurn,
// pinsHeader, expectedHeaderChanges, expectedPromptChanges). It is the
// same shape dsh packages/test-support/session-snapshot's manifest.ts
// parses — go-harness uses the same field names so future sync tools
// (Phase E) can share machinery.
//
// # Recording discipline
//
// RecordOnce drives a fresh Boot, captures session.v1.jsonl from the
// session-persistence store and stdout.expected.jsonl from the Recorder,
// and writes the canonical sidecars. Recorded fixtures are committed as
// the test data for that scenario — never re-recorded by default. A
// `RECORD=1` env-var opt-in (testkit.RecordForce) is reserved for
// deliberate re-records; Phase C.2's policy is "record once, commit".
package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Manifest is the per-scenario metadata. Field names match the dsh
// SnapshotManifest (packages/test-support/session-snapshot/src/manifest.ts)
// so future tooling can share parsing.
type Manifest struct {
	Name                  string `yaml:"name"`
	Profile               string `yaml:"profile"`
	Recorded              bool   `yaml:"recorded"`
	HasModelTurn          bool   `yaml:"hasModelTurn"`
	PinsHeader            bool   `yaml:"pinsHeader,omitempty"`
	ExpectedHeaderChanges int    `yaml:"expectedHeaderChanges,omitempty"`
	ExpectedPromptChanges int    `yaml:"expectedPromptChanges,omitempty"`
	WorkspaceDir          string `yaml:"workspaceDir,omitempty"`
	SessionFormat         string `yaml:"sessionFormat,omitempty"`
}

// StdoutFrame is one decoded JSONL frame from the recorded stdout
// transcript. The wire shape is the canonical session/event envelope
// (gateway.Hub broadcasts `session/event` frames with `type` discriminated
// payloads underneath).
type StdoutFrame map[string]any

// SidecarPaths lists the canonical sidecar filenames for one scenario.
const (
	ManifestFile       = "snapshot.yml"
	SessionFile        = "session.v1.jsonl"
	StdoutFile         = "stdout.expected.jsonl"
	SystemPromptFile   = "system-prompt.expected.md"
	ToolSchemasFile    = "tool-schemas.expected.json"
	ReplayOverrideFile = "replay.override.json"
)

// SnapshotDir is the on-disk representation of one scenario. It wraps
// the path so writes go to the canonical names and reads return the
// canonical parsed form.
type SnapshotDir string

// NewSnapshotDir returns the absolute path of a scenario directory inside
// the snapshots/ root. The directory itself is created on first Write.
func NewSnapshotDir(root, scenario string) SnapshotDir {
	return SnapshotDir(filepath.Join(root, scenario))
}

// Path returns the absolute path of the scenario directory.
func (d SnapshotDir) Path() string { return string(d) }

// Join returns an absolute path inside the scenario directory.
func (d SnapshotDir) Join(name string) string { return filepath.Join(string(d), name) }

// WriteManifest writes the scenario manifest as YAML. The serialization
// is a hand-written minimal subset (we do not pull in yaml.v3 in testkit
// to avoid the import — the manifest is small enough that the explicit
// field emission is fine).
func (d SnapshotDir) WriteManifest(t *testing.T, m Manifest) {
	t.Helper()
	if err := os.MkdirAll(d.Path(), 0o755); err != nil {
		t.Fatalf("snapshot %s: mkdir: %v", m.Name, err)
	}
	var b strings.Builder
	b.WriteString("name: " + m.Name + "\n")
	if m.Profile != "" {
		b.WriteString("profile: " + m.Profile + "\n")
	}
	b.WriteString("recorded: " + boolStr(m.Recorded) + "\n")
	b.WriteString("hasModelTurn: " + boolStr(m.HasModelTurn) + "\n")
	if m.PinsHeader {
		b.WriteString("pinsHeader: true\n")
	}
	if m.ExpectedHeaderChanges > 0 {
		b.WriteString("expectedHeaderChanges: " + itoa(m.ExpectedHeaderChanges) + "\n")
	}
	if m.ExpectedPromptChanges > 0 {
		b.WriteString("expectedPromptChanges: " + itoa(m.ExpectedPromptChanges) + "\n")
	}
	if m.WorkspaceDir != "" {
		b.WriteString("workspaceDir: " + m.WorkspaceDir + "\n")
	}
	if m.SessionFormat != "" {
		b.WriteString("sessionFormat: " + m.SessionFormat + "\n")
	}
	if err := os.WriteFile(d.Join(ManifestFile), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("snapshot %s: write manifest: %v", m.Name, err)
	}
}

// WriteStdout writes the recorded stdout transcript (one JSON frame per
// line, newline-terminated). The canonical ordering matches what a
// browser would have observed on the WS downlink.
func (d SnapshotDir) WriteStdout(t *testing.T, frames []StdoutFrame) {
	t.Helper()
	if err := os.MkdirAll(d.Path(), 0o755); err != nil {
		t.Fatalf("snapshot: mkdir: %v", err)
	}
	var b strings.Builder
	for _, f := range frames {
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("snapshot: marshal frame: %v", err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(d.Join(StdoutFile), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("snapshot: write stdout: %v", err)
	}
}

// ReadStdout reads the committed stdout transcript back as JSONL frames.
// Phase C.1 replay uses this to assert byte-for-byte equality.
func ReadStdout(t *testing.T, dir SnapshotDir) []StdoutFrame {
	t.Helper()
	raw, err := os.ReadFile(dir.Join(StdoutFile))
	if err != nil {
		t.Fatalf("snapshot %s: read stdout: %v", dir.Path(), err)
	}
	out := make([]StdoutFrame, 0)
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		var f StdoutFrame
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("snapshot %s: parse stdout line: %v", dir.Path(), err)
		}
		out = append(out, f)
	}
	return out
}

// CompareStdout asserts two stdout transcripts are equal under canonical
// JSON ordering (sorted keys). Volatile values (session id, timestamp)
// are scrubbed by the caller before reaching this helper — Phase C.2
// expects the snapshot's `scrubSnapshot(...)` step to run upstream.
func CompareStdout(t *testing.T, got, want []StdoutFrame) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("snapshot stdout: frame count %d != %d", len(got), len(want))
	}
	for i := range got {
		gotJSON, _ := json.Marshal(got[i])
		wantJSON, _ := json.Marshal(want[i])
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("snapshot stdout: frame %d\n got: %s\nwant: %s", i, gotJSON, wantJSON)
		}
	}
}

// Scenarios discovers every committed scenario directory under root. It
// returns the directory names sorted alphabetically — the canonical order
// for "no orphans" assertions (mirroring dsh's "every scenario directory
// is registered" test in session-snapshot's suite.spec.ts).
func Scenarios(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]string, 0)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// --- minimal helpers (avoid pulling in fmt/strconv just for these) ---

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func itoa(n int) string {
	// Reuse the strconv-free idiom: n in {0..9} is enough for Phase C.1's
	// expected*Counts fields. Tests with larger counts graduate to Phase D.
	if n == 0 {
		return "0"
	}
	if n < 0 {
		return "-" + itoa(-n)
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
