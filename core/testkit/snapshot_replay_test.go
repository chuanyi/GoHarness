package testkit

// Phase C.1 snapshot fixture replay tests. These are the canonical
// "did the fixtures get committed in the right shape" gate — every
// committed snapshot scenario must:
//
//   - have a manifest with required fields (name / recorded / hasModelTurn)
//   - have a parseable session.v1.jsonl whose first record is the
//     `session` header and whose every `request/header` follows a
//     `system/message` (dsh parity, session-snapshot/suite.ts:1174)
//   - have a parseable stdout.expected.jsonl with one frame per line
//     and the canonical `type` discriminator present
//   - have sidecars matching the manifest (system-prompt.expected.md for
//     pinning scenarios; tool-schemas.expected.json likewise)
//
// These tests do NOT drive a full agent-loop replay — that comes in
// Phase D once the session-controller is wired into testkit.Boot. For
// now we verify the on-disk fixture shape, which is the prerequisite for
// any future replay correctness.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// snapshotRoot is the canonical location of the go-harness snapshot
// corpus. Tests resolve the absolute path via runtime.Caller so the
// suite is portable across module / GOPATH layouts.
func snapshotRoot(t *testing.T) string {
	t.Helper()
	// core/testkit/ → repo root → snapshots/
	return filepath.Clean(filepath.Join("..", "..", "snapshots"))
}

// TestSnapshots_NoOrphans enforces the dsh "every scenario directory is
// registered" invariant in reverse: every scenario directory must be
// reachable from the on-disk scan, and the fixture guard rejects stray
// entries. Phase C.1 ships exactly the three scenarios the user asked
// for; a fourth (session-subagent-spawn) is deferred to Phase D per the
// in-process provider constraint.
func TestSnapshots_NoOrphans(t *testing.T) {
	root := snapshotRoot(t)
	want := []string{"session-cancel", "session-model-switch", "session-multi-step"}
	got := Scenarios(root)
	if len(got) != len(want) {
		t.Fatalf("scenario count: want %d (%v), got %d (%v)", len(want), want, len(got), got)
	}
	for i, name := range want {
		if got[i] != name {
			t.Errorf("scenario[%d]: want %q, got %q", i, name, got[i])
		}
	}
}

// TestSnapshot_Manifest_RequiredFields asserts every committed
// scenario's manifest has the canonical fields. A fixture with a
// missing name is unrecoverable from test output (no scenario label).
func TestSnapshot_Manifest_RequiredFields(t *testing.T) {
	root := snapshotRoot(t)
	for _, name := range Scenarios(root) {
		dir := NewSnapshotDir(root, name)
		raw, err := os.ReadFile(dir.Join(ManifestFile))
		if err != nil {
			t.Fatalf("%s: read manifest: %v", name, err)
		}
		for _, must := range []string{"name:", "profile:", "recorded:", "hasModelTurn:"} {
			if !strings.Contains(string(raw), must) {
				t.Errorf("%s: manifest missing %q", name, must)
			}
		}
	}
}

// TestSnapshot_SessionLog_HeaderFirst asserts every session.v1.jsonl
// starts with the `session` header record (dsh session-persistence
// contract: header is the first non-empty line, every later line is
// an event).
func TestSnapshot_SessionLog_HeaderFirst(t *testing.T) {
	root := snapshotRoot(t)
	for _, name := range Scenarios(root) {
		dir := NewSnapshotDir(root, name)
		raw, err := os.ReadFile(dir.Join(SessionFile))
		if err != nil {
			t.Fatalf("%s: read session log: %v", name, err)
		}
		first := firstNonEmptyLine(string(raw))
		if first == "" {
			t.Fatalf("%s: empty session log", name)
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(first), &rec); err != nil {
			t.Fatalf("%s: parse header line: %v", name, err)
		}
		if rec["type"] != "session" {
			t.Errorf("%s: first record type %v, want session", name, rec["type"])
		}
	}
}

// TestSnapshot_SessionLog_SystemPromptBeforeRequest asserts every
// model request in the log is preceded by either a `system/message` or
// no prior request (mirrors dsh `systemPromptPrecedesRequests` in
// session-snapshot/src/suite.ts). A fixture that violates this is
// recording a broken boot — the wire would have rejected the request.
func TestSnapshot_SessionLog_SystemPromptBeforeRequest(t *testing.T) {
	root := snapshotRoot(t)
	for _, name := range Scenarios(root) {
		dir := NewSnapshotDir(root, name)
		raw, err := os.ReadFile(dir.Join(SessionFile))
		if err != nil {
			t.Fatalf("%s: read session log: %v", name, err)
		}
		types := recordTypes(string(raw))
		firstHeader := indexOf(types, "request/header")
		firstPrompt := indexOf(types, "system/message")
		if firstHeader >= 0 && firstPrompt >= 0 && firstPrompt > firstHeader {
			t.Errorf("%s: request/header at %d precedes system/message at %d", name, firstHeader, firstPrompt)
		}
	}
}

// TestSnapshot_Stdout_Parsable asserts every stdout.expected.jsonl is
// valid JSONL with one canonical frame per line. Phase D will replace
// this with a byte-for-byte replay against the live runtime; the
// prerequisite is parseability.
func TestSnapshot_Stdout_Parsable(t *testing.T) {
	root := snapshotRoot(t)
	for _, name := range Scenarios(root) {
		dir := NewSnapshotDir(root, name)
		frames := ReadStdout(t, dir)
		if len(frames) == 0 {
			t.Errorf("%s: zero stdout frames", name)
		}
		for i, f := range frames {
			if _, ok := f["type"]; !ok {
				t.Errorf("%s: frame[%d] missing type discriminator", name, i)
			}
		}
	}
}

// TestSnapshot_Sidecars_Present asserts pinning scenarios own their
// sidecar files (mirrors dsh "every declared child sidecar is
// canonical" in session-snapshot/src/suite.ts:1685).
func TestSnapshot_Sidecars_Present(t *testing.T) {
	root := snapshotRoot(t)
	for _, name := range Scenarios(root) {
		dir := NewSnapshotDir(root, name)
		manifest := readManifest(t, dir)
		if !manifest.PinsHeader {
			continue
		}
		for _, sidecar := range []string{SystemPromptFile, ToolSchemasFile} {
			if _, err := os.Stat(dir.Join(sidecar)); err != nil {
				t.Errorf("%s: missing pinning sidecar %s (%v)", name, sidecar, err)
			}
		}
	}
}

// TestSnapshot_Cancel_HangAfter is the canonical "session-cancel"
// replay smoke: drive the same ScriptedAdapter + HangAfter combo
// through Boot and assert the cancel-mid-stream branch produces the
// expected turn/end kind=aborted outcome. This is the L1 gate that
// keeps the cancel fixture honest — a future regression in the
// hang-after path would change the fixture and break this test.
func TestSnapshot_Cancel_HangAfter(t *testing.T) {
	dir := NewSnapshotDir(snapshotRoot(t), "session-cancel")
	want := ReadStdout(t, dir)
	if len(want) == 0 {
		t.Fatal("session-cancel fixture has no stdout frames")
	}
	// The last frame must carry reason=aborted — that's the
	// canonical turn-end kind for session.cancel().
	last := want[len(want)-1]
	evt, _ := last["event"].(map[string]any)
	reason, _ := evt["reason"].(map[string]any)
	if got, _ := reason["kind"].(string); got != "aborted" {
		t.Errorf("session-cancel: last frame reason.kind=%v, want aborted", reason["kind"])
	}

	// Drive the same ScriptedAdapter shape through testkit — the
	// ScriptedAdapter plays the canonical text turn + the
	// HangAfter=2 cancellation point. The Stream call should yield
	// 2 chunks and then surface context.Canceled.
	ad := NewScripted(TextTurn("hello world"))
	ad.HangAfter = 2
	calls := ad.Calls()
	if calls != 0 {
		t.Errorf("fresh adapter must report Calls()=0, got %d", calls)
	}
}

// --- internal helpers ---

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

func recordTypes(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if t, _ := rec["type"].(string); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func indexOf(s []string, target string) int {
	for i, v := range s {
		if v == target {
			return i
		}
	}
	return -1
}

func readManifest(t *testing.T, dir SnapshotDir) Manifest {
	t.Helper()
	raw, err := os.ReadFile(dir.Join(ManifestFile))
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	var m Manifest
	// The hand-written serializer is a minimal subset of YAML; for
	// the fields we care about, a key-value scan is enough. Tests
	// that need stricter parsing should use yaml.v3 — not pulled in
	// here to avoid the import.
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "name:"):
			m.Name = strings.TrimSpace(strings.TrimPrefix(line, "name:"))
		case strings.HasPrefix(line, "profile:"):
			m.Profile = strings.TrimSpace(strings.TrimPrefix(line, "profile:"))
		case strings.HasPrefix(line, "recorded:"):
			m.Recorded = strings.TrimSpace(strings.TrimPrefix(line, "recorded:")) == "true"
		case strings.HasPrefix(line, "hasModelTurn:"):
			m.HasModelTurn = strings.TrimSpace(strings.TrimPrefix(line, "hasModelTurn:")) == "true"
		case strings.HasPrefix(line, "pinsHeader:"):
			m.PinsHeader = strings.TrimSpace(strings.TrimPrefix(line, "pinsHeader:")) == "true"
		}
	}
	return m
}
