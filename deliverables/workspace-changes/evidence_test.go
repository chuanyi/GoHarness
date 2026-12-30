package workspacechanges

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go-harness/core/session"
	"go-harness/core/tools"
)

// Drive the real recorder queue, on-disk git trees and round-tripped session
// events. Keep the write and result separate to interleave external edits.
func TestWriteEvidenceAcrossTurn(t *testing.T) {
	requireGit(t)
	h := newHarness(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "config", "core.autocrlf", "false")
	put := func(name, text string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(repo, name), []byte(text), 0600))
	}
	put("dirty", "committed-original")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "base")
	put("dirty", "USER")
	for _, p := range []string{"before", "between", "after", "manual", "shell", "failed", "missing", "cancel", "overlap", "ambiguous", "incomplete"} {
		put(p, "initial")
	}

	s := h.store.Prepare("one", session.PrepareOptions{Cwd: repo})
	s.Append("turn/start", map[string]any{"turn": 1})
	h.svc.get("one").settled()
	call := func(path, id, text string) {
		t.Helper()
		prior, err := os.ReadFile(filepath.Join(repo, path))
		op := "update"
		var before any = string(prior)
		if os.IsNotExist(err) {
			op = "create"
			before = nil
		} else {
			must(t, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.svc.beforeToolRun(tools.ExecutionInput{Session: s, CallID: id, Name: "write", Arguments: map[string]any{"file_path": path, "content": text}, Signal: ctx})
		put(path, text)
		if path == "missing" {
			return
		}
		if path == "cancel" {
			cancel()
		}
		if path == "ambiguous" {
			before = "different basis"
		}
		data := map[string]any{"name": "write", "turn": 1, "callId": id,
			"message": map[string]any{"role": "tool", "toolCallId": id, "isError": path == "failed"},
			"value":   map[string]any{"path": path, "before": before, "after": text, "operation": op}}
		if path == "incomplete" {
			delete(data, "message")
		}
		s.Append("tool/result", data)
	}
	put("manual", "USER")
	put("only-user", "USER")
	put("shell", "shell")
	s.Append("tool/result", map[string]any{"turn": 1, "name": "bash", "callId": "shell"})
	call("dirty", "one", "middle")
	call("dirty", "two", "final")
	call("created", "create", "new")
	put("before", "USER")
	call("before", "pre", "final")
	call("between", "mid1", "middle")
	put("between", "USER")
	call("between", "mid2", "final")
	call("after", "post", "middle")
	put("after", "USER")
	for _, p := range []string{"failed", "missing", "cancel", "ambiguous", "incomplete"} {
		call(p, p, "partial")
	}
	call("overlap", "dup", "one")
	call("overlap", "dup", "two")

	h.svc.TurnStopping(context.Background(), "one", 1)
	events := changesEvents(s)
	if len(events) != 1 {
		t.Fatalf("events %v, warnings %v", events, h.warns)
	}
	seq := events[0].Seq
	sum, ok := h.svc.Summary("one", seq)
	if !ok || len(sum.Files) != 14 {
		t.Fatalf("summary %+v", sum)
	}
	for i, f := range sum.Files {
		want := f.Path == "dirty" || f.Path == "created"
		if f.ToolVerified != want {
			t.Errorf("%s verified=%t, want %t", f.Path, f.ToolVerified, want)
		}
		if f.Path == "dirty" {
			diff, err := h.svc.Diff(context.Background(), "one", seq, i)
			must(t, err)
			if diff == nil || len(diff.Hunks) != 1 || len(diff.Hunks[0].Lines) != 2 || diff.Hunks[0].Lines[0] != "-USER" || diff.Hunks[0].Lines[1] != "+final" {
				t.Fatalf("dirty diff %+v", diff)
			}
		}
	}
	s.Append("turn/end", map[string]any{"turn": 1})
	s.Append("turn/start", map[string]any{"turn": 2})
	h.svc.get("one").settled()
	put("dirty", "next user")
	s.Append("tool/result", map[string]any{"turn": 2, "name": "bash", "callId": "one"})
	h.svc.TurnStopping(context.Background(), "one", 2)
	next, ok := h.svc.Summary("one", changesEvents(s)[1].Seq)
	if !ok || len(next.Files) != 1 || next.Files[0].ToolVerified {
		t.Fatalf("leaked evidence: %+v", next)
	}
}

func TestWriteEvidenceIsolation(t *testing.T) {
	requireGit(t)
	h := newHarness(t)
	var sessions []*session.Session
	for _, id := range []string{"a", "b"} {
		repo := t.TempDir()
		git(t, repo, "init", "-q")
		s := h.store.Prepare(id, session.PrepareOptions{Cwd: repo})
		sessions = append(sessions, s)
		s.Append("turn/start", map[string]any{"turn": 1})
		h.svc.get(id).settled()
		if id == "a" {
			h.svc.beforeToolRun(tools.ExecutionInput{Session: s, Name: "str_replace_editor", CallID: "same", Arguments: map[string]any{"path": "file", "command": "create", "file_text": "identical"}})
		}
		must(t, os.WriteFile(filepath.Join(repo, "file"), []byte("identical"), 0600))
	}
	for _, s := range sessions {
		s.Append("tool/result", map[string]any{"turn": 1, "name": "str_replace_editor", "callId": "same", "message": map[string]any{"role": "tool", "toolCallId": "same"}, "value": map[string]any{"path": "file", "created": true}})
		h.svc.TurnStopping(context.Background(), s.ID(), 1)
		sum, ok := h.svc.Summary(s.ID(), changesEvents(s)[0].Seq)
		if !ok || len(sum.Files) != 1 || sum.Files[0].ToolVerified != (s.ID() == "a") {
			t.Fatalf("%s: %+v", s.ID(), sum)
		}
	}
}

func TestEditSourceRequiresNormalStop(t *testing.T) {
	requireGit(t)
	h := newHarness(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	file := filepath.Join(repo, "note")
	must(t, os.WriteFile(file, []byte("initial"), 0600))
	s := h.store.Prepare("edits", session.PrepareOptions{Cwd: repo})
	before := "initial"
	for i, after := range []string{"first", "interrupted"} {
		turn := i + 1
		s.Append("turn/start", map[string]any{"turn": turn})
		h.svc.beforeToolRun(tools.ExecutionInput{Session: s, CallID: "reused", Name: "edit",
			Arguments: map[string]any{"file_path": "note", "old_string": before, "new_string": after}})
		must(t, os.WriteFile(file, []byte(after), 0600))
		s.Append("tool/result", map[string]any{"turn": turn, "name": "edit", "callId": "reused",
			"message": map[string]any{"role": "tool", "toolCallId": "reused"},
			"value":   map[string]any{"path": "note", "before": before, "after": after}})
		if turn == 1 {
			h.svc.TurnStopping(context.Background(), s.ID(), turn)
		}
		s.Append("turn/end", map[string]any{"turn": turn})
		h.svc.get(s.ID()).settled()
		events := changesEvents(s)
		if len(events) != turn {
			t.Fatalf("events %v", events)
		}
		sum, ok := h.svc.Summary(s.ID(), events[i].Seq)
		if !ok || len(sum.Files) != 1 || sum.Files[0].ToolVerified != (turn == 1) {
			t.Fatalf("turn %d: %+v", turn, sum)
		}
		before = after
	}
}

func TestLegacyChangeIsUnconfirmed(t *testing.T) {
	var f ChangedFile
	must(t, json.Unmarshal([]byte(`{"path":"old","added":1}`), &f))
	if f.ToolVerified || f.Path != "old" {
		t.Fatalf("legacy %+v", f)
	}
}

func TestWorktreeSnapshotEndpoints(t *testing.T) {
	requireGit(t)
	h := newHarness(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "config", "core.autocrlf", "false")
	stamp := time.Unix(1700000000, 0)
	put := func(name, text string) {
		t.Helper()
		path := filepath.Join(repo, name)
		must(t, os.WriteFile(path, []byte(text), 0600))
		must(t, os.Chtimes(path, stamp, stamp))
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(repo, name))
		must(t, err)
		return b
	}
	// All tracked entries have the same stat timestamp at both endpoints.
	// The final manual and post-tool edits also match the staged length.
	cases := []struct {
		name, before, manualBefore, first, second, manualAfter, want string
		verified                                                     bool
	}{
		{"dirty", "USER!!", "", "finalTool", "", "", "finalTool", true},
		{"normal", "unstaged", "", "normal-end", "", "", "normal-end", true},
		{"staged-only", "staged", "", "changed", "", "", "changed", true},
		{"before", "V1----", "V2----", "V3----", "", "", "V3----", false},
		{"after", "V1----", "", "V2----", "", "V3----", "V3----", false},
		{"chain", "V1----", "", "V2----", "V3----", "", "V3----", true},
		{"manual", "staged", "", "", "", "manual", "manual", false},
		{"shell", "staged", "", "", "", "shell!", "shell!", false},
		{"untracked", "free", "", "free-end", "", "", "free-end", true},
	}
	for _, c := range cases[:len(cases)-1] {
		put(c.name, "committed")
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "base")
	for _, c := range cases[:len(cases)-1] {
		put(c.name, "staged")
	}
	git(t, repo, "add", ".")
	index := read(".git/index")
	for _, c := range cases {
		put(c.name, c.before)
	}
	// A now-ignored tracked path must still participate.
	put(".gitignore", "normal\n")
	s := h.store.Prepare("endpoints", session.PrepareOptions{Cwd: repo})
	s.Append("turn/start", map[string]any{"turn": 1})
	h.svc.get(s.ID()).settled()
	if !bytes.Equal(index, read(".git/index")) {
		t.Fatal("baseline modified index")
	}
	for _, c := range cases {
		if c.manualBefore != "" {
			put(c.name, c.manualBefore)
		}
		for _, next := range []string{c.first, c.second} {
			if next == "" {
				continue
			}
			id := c.name + next
			prior := string(read(c.name))
			h.svc.beforeToolRun(tools.ExecutionInput{Session: s, CallID: id, Name: "write", Arguments: map[string]any{"file_path": c.name, "content": next}})
			put(c.name, next)
			s.Append("tool/result", map[string]any{"name": "write", "turn": 1, "callId": id,
				"message": map[string]any{"role": "tool", "toolCallId": id},
				"value":   map[string]any{"path": c.name, "before": prior, "after": next, "operation": "update"}})
		}
		if c.manualAfter != "" {
			put(c.name, c.manualAfter)
		}
		if c.name == "shell" {
			s.Append("tool/result", map[string]any{"turn": 1, "name": "bash", "callId": "shell"})
		}
	}
	h.svc.TurnStopping(context.Background(), s.ID(), 1)
	events := changesEvents(s)
	if len(events) != 1 {
		t.Fatalf("events %v warnings %v", events, h.warns)
	}
	seq := events[0].Seq
	sum, ok := h.svc.Summary(s.ID(), seq)
	if !ok || len(sum.Files) != len(cases) {
		t.Fatalf("summary %+v", sum)
	}
	for _, c := range cases {
		found := false
		for i, f := range sum.Files {
			if f.Path != c.name {
				continue
			}
			found = true
			diff, err := h.svc.Diff(context.Background(), s.ID(), seq, i)
			must(t, err)
			if f.ToolVerified != c.verified || diff == nil || len(diff.Hunks) != 1 || len(diff.Hunks[0].Lines) != 2 || diff.Hunks[0].Lines[0] != "-"+c.before || diff.Hunks[0].Lines[1] != "+"+c.want {
				t.Errorf("%s verified=%v diff=%+v", c.name, f.ToolVerified, diff)
			}
			if string(read(c.name)) != c.want {
				t.Errorf("disk changed: %s", c.name)
			}
		}
		if !found {
			t.Errorf("missing %s", c.name)
		}
	}
	if !bytes.Equal(index, read(".git/index")) {
		t.Fatal("snapshot modified index")
	}
	git(t, repo, "fsck", "--full")
}

func TestSnapshotWithoutIndex(t *testing.T) {
	requireGit(t)
	for _, kind := range []string{"empty", "untracked", "non-git"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			dir := t.TempDir()
			if kind != "non-git" {
				git(t, dir, "init", "-q")
			}
			want := []string{"+updated"}
			if kind != "empty" {
				must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("existing"), 0600))
				want = []string{"-existing", "+updated"}
			}
			s := h.store.Prepare(kind, session.PrepareOptions{Cwd: dir})
			s.Append("turn/start", map[string]any{"turn": 1})
			h.write(t, s, "file", "updated")
			h.svc.TurnStopping(t.Context(), kind, 1)
			events := changesEvents(s)
			if len(events) != 1 {
				t.Fatalf("events %v warnings %v", events, h.warns)
			}
			seq := events[0].Seq
			sum, ok := h.svc.Summary(kind, seq)
			if !ok || len(sum.Files) != 1 || (sum.Snapshot == nil) != (kind == "non-git") || sum.Files[0].ToolVerified {
				t.Fatalf("incomplete tool result: %+v", sum)
			}
			diff, err := h.svc.Diff(t.Context(), kind, seq, 0)
			must(t, err)
			if diff == nil || len(diff.Hunks) != 1 || !slices.Equal(diff.Hunks[0].Lines, want) {
				t.Fatalf("diff %+v", diff)
			}
			absent(t, filepath.Join(dir, ".git", "index"))
		})
	}
}

func TestSnapshotRejectsIncompleteIndex(t *testing.T) {
	requireGit(t)
	h := newHarness(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	must(t, os.WriteFile(filepath.Join(repo, "tracked"), []byte("base"), 0600))
	git(t, repo, "add", ".")
	git(t, repo, "update-index", "--skip-worktree", "tracked")
	s := h.store.Prepare("sparse", session.PrepareOptions{Cwd: repo})
	s.Append("turn/start", map[string]any{"turn": 1})
	h.svc.get(s.ID()).settled()
	h.write(t, s, "other", "new")
	h.svc.TurnStopping(context.Background(), s.ID(), 1)
	if len(h.warns) == 0 || len(changesEvents(s)) != 0 {
		t.Fatalf("expected warning without a partial summary: %v, %v", h.warns, changesEvents(s))
	}
}
