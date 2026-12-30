package workspacechanges

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

func strp(s string) *string { return &s }

// TestCompareTextMatchesJsdiff pins the hunks to jsdiff 9 structuredPatch
// output (context 3) for the same inputs, as dsh compareText produces them.
func TestCompareTextMatchesJsdiff(t *testing.T) {
	cases := []struct {
		before, after *string
		want          string
	}{
		{strp(""), strp("a\nb"), `[{"oldStart":1,"oldLines":0,"newStart":1,"newLines":2,"lines":["+a","+b"]}]`},
		{strp("a\nb\nc"), strp(""), `[{"oldStart":1,"oldLines":3,"newStart":1,"newLines":0,"lines":["-a","-b","-c"]}]`},
		{strp("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm"), strp("a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nL\nm"),
			`[{"oldStart":1,"oldLines":5,"newStart":1,"newLines":5,"lines":[" a","-b","+B"," c"," d"," e"]},{"oldStart":9,"oldLines":5,"newStart":9,"newLines":5,"lines":[" i"," j"," k","-l","+L"," m"]}]`},
		{strp("1\n2\n3\n4\n5\n6\n7\n8"), strp("1\n2\nX\n4\n5\n6\nY\n8"),
			`[{"oldStart":1,"oldLines":8,"newStart":1,"newLines":8,"lines":[" 1"," 2","-3","+X"," 4"," 5"," 6","-7","+Y"," 8"]}]`},
		{strp("same\n"), strp("same"), `[]`},
		{strp("x\ny\nz"), strp("x\nq\nr\nz"), `[{"oldStart":1,"oldLines":3,"newStart":1,"newLines":4,"lines":[" x","-y","+q","+r"," z"]}]`},
		{nil, strp("n"), `[{"oldStart":1,"oldLines":0,"newStart":1,"newLines":1,"lines":["+n"]}]`},
	}
	for i, c := range cases {
		got := compareText(c.before, c.after, time.Second)
		raw, _ := json.Marshal(got.hunks)
		if string(raw) != c.want {
			t.Errorf("case %d:\n got %s\nwant %s", i, raw, c.want)
		}
		if got.coarse {
			t.Errorf("case %d: unexpected coarse", i)
		}
	}
}

func TestCompareTextCoarseOnTimeout(t *testing.T) {
	var a, b strings.Builder
	for i := 0; i < 3000; i++ {
		a.WriteString("a" + string(rune('0'+i%10)) + "\n")
		b.WriteString("b" + string(rune('0'+i%7)) + "\n")
	}
	as, bs := a.String(), b.String()
	got := compareText(&as, &bs, 0)
	if !got.coarse || len(got.hunks) != 1 || got.added != 3000 || got.deleted != 3000 {
		t.Fatalf("coarse=%v hunks=%d +%d -%d", got.coarse, len(got.hunks), got.added, got.deleted)
	}
}

func TestParseNumstat(t *testing.T) {
	out := "1\t2\ta.txt\x00-\t-\timg.png\x003\t0\t\x00old name.txt\x00new\tname.txt\x00"
	got, err := parseNumstat(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []numstatEntry{
		{path: "a.txt", added: 1, deleted: 2},
		{path: "img.png", binary: true},
		{status: "renamed", path: "new\tname.txt", oldPath: "old name.txt", added: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if _, err := parseNumstat("1\t2\ta"); err == nil {
		t.Fatal("unterminated output must fail")
	}
}

func TestMutationPath(t *testing.T) {
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"write", map[string]any{"file_path": "a", "content": "x"}, "a"},
		{"write", map[string]any{"file_path": "a"}, ""},
		{"edit", map[string]any{"file_path": "b", "old_string": "x", "new_string": "y"}, "b"},
		{"str_replace_editor", map[string]any{"command": "view", "path": "c"}, ""},
		{"str_replace_editor", map[string]any{"command": "insert", "path": "c"}, "c"},
		{"read", map[string]any{"file_path": "a"}, ""},
		{"write", map[string]any{"file_path": "  ", "content": "x"}, ""},
	} {
		if got := mutationPath(c.name, c.args); got != c.want {
			t.Errorf("%s %v = %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

// harness wires the service onto a live store and tool runtime with a
// minimal `write` tool that writes relative to the Session working
// directory.
type harness struct {
	store *session.Store
	rt    *tools.ToolRuntime
	svc   *Service
	warns []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := cordis.New()
	h := &harness{store: session.NewStore(ctx), rt: tools.NewRuntime(ctx)}
	h.svc = NewService(h.store, DefaultConfig(), func(m string) { h.warns = append(h.warns, m) })
	if _, err := cordis.On(ctx, session.SessionEvent, h.svc.onEvent); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.On(ctx, session.SessionDisposed, func(p session.DisposedPayload) { h.svc.forget(p.SessionID) }); err != nil {
		t.Fatal(err)
	}
	h.rt.AddPreRunHook(h.svc.beforeToolRun)
	if _, err := h.rt.Register(&tools.ToolDefinition{
		Name:       "write",
		Parameters: losslessjson.MustUnmarshal([]byte(`{"type":"object"}`)),
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			m := args.(map[string]any)
			p := m["file_path"].(string)
			if !filepath.IsAbs(p) {
				p = filepath.Join(rc.Session.Header().Cwd, p)
			}
			return map[string]any{}, os.WriteFile(p, []byte(m["content"].(string)), 0o600)
		},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.svc.Close)
	return h
}

func (h *harness) write(t *testing.T, sess *session.Session, path, content string) {
	t.Helper()
	res, err := h.rt.Execute(tools.ExecutionInput{
		CallID: "c-" + path, Name: "write", Session: sess, AgentID: sess.ID(),
		Arguments: map[string]any{"file_path": path, "content": content},
	})
	if err != nil || res.IsError {
		t.Fatalf("write %s: %v %v", path, err, res.Error)
	}
	sess.Append("tool/result", map[string]any{"turn": 1, "callId": "c-" + path})
}

func changesEvents(sess *session.Session) []session.Event {
	var out []session.Event
	for _, ev := range sess.Events() {
		if ev.Type == "workspace/changes" {
			out = append(out, ev)
		}
	}
	return out
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed on this host")
	}
}

func TestRecordsGitSnapshotAndIgnoredCaptures(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	must(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\nthree\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.log\n"), 0o600))
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "init")
	must(t, os.WriteFile(filepath.Join(repo, "keep.log"), []byte("ignored before\n"), 0o600))
	outside, err := os.CreateTemp("", "wc-outside-*.txt")
	must(t, err)
	_ = outside.Close()
	defer func() { _ = os.Remove(outside.Name()) }()

	h := newHarness(t)
	sess := h.store.Prepare("s1", session.PrepareOptions{Cwd: repo})
	sess.Append("turn/start", map[string]any{"turn": 1})
	// A shell-style edit git sees, a tool edit of an ignored file git does
	// not, and a scratch file under the temporary root.
	h.write(t, sess, "keep.log", "ignored after\n")
	h.write(t, sess, outside.Name(), "scratch\n")
	must(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\nTWO\nthree\nfour\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(repo, "new.txt"), []byte("fresh\n"), 0o600))
	h.svc.TurnStopping(context.Background(), "s1", 1)

	evs := changesEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("workspace/changes events = %d (warns %v)", len(evs), h.warns)
	}
	sum, ok := h.svc.Summary("s1", evs[0].Seq)
	if !ok {
		t.Fatal("summary missing")
	}
	var names []string
	for _, f := range sum.Files {
		if f.Status != map[string]string{"a.txt": "modified", "keep.log": "modified", "new.txt": "added"}[f.Display] {
			t.Fatalf("unexpected status %+v", f)
		}
		names = append(names, f.Display)
	}
	if !reflect.DeepEqual(names, []string{"a.txt", "keep.log", "new.txt"}) {
		t.Fatalf("files = %v", names)
	}
	if sum.Turn != 1 || sum.Total != 3 || sum.Added != 4 || sum.Deleted != 2 || sum.Snapshot == nil {
		t.Fatalf("summary = %+v", sum)
	}
	if a := sum.Files[0]; a.Added != 2 || a.Deleted != 1 || a.Path != "a.txt" {
		t.Fatalf("a.txt = %+v", a)
	}
	d, err := h.svc.Diff(context.Background(), "s1", evs[0].Seq, 0)
	if err != nil || d == nil || d.Kind != "text" || !d.Before || !d.After {
		t.Fatalf("diff a.txt = %+v %v", d, err)
	}
	raw, _ := json.Marshal(d.Wire()["hunks"])
	if string(raw) != `[{"oldStart":1,"oldLines":3,"newStart":1,"newLines":4,"lines":[" one","-two","+TWO"," three","+four"]}]` {
		t.Fatalf("hunks = %s", raw)
	}
	d, _ = h.svc.Diff(context.Background(), "s1", evs[0].Seq, 1)
	raw, _ = json.Marshal(d.Wire())
	if !strings.Contains(string(raw), `"lines":["-ignored before","+ignored after"]`) {
		t.Fatalf("keep.log diff = %s", raw)
	}
	d, _ = h.svc.Diff(context.Background(), "s1", evs[0].Seq, 2)
	if d.Before || !d.After {
		t.Fatalf("new.txt sides = %+v", d)
	}
	if d, _ := h.svc.Diff(context.Background(), "s1", evs[0].Seq, 3); d != nil {
		t.Fatal("out-of-range index must be nil")
	}
	// The repository itself is untouched: no staged changes appear.
	cmd := exec.Command("git", "diff", "--cached", "--name-only")
	cmd.Dir = repo
	out, _ := cmd.Output()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("snapshot staged into the repository index: %q", out)
	}
	// turn/end after the in-turn record adds nothing.
	sess.Append("turn/end", map[string]any{"turn": 1})
	h.svc.get("s1").settled()
	if n := len(changesEvents(sess)); n != 1 {
		t.Fatalf("events after turn/end = %d", n)
	}
	// Disposal forgets the summaries.
	h.svc.forget("s1")
	if _, ok := h.svc.Summary("s1", evs[0].Seq); ok {
		t.Fatal("summary survived disposal")
	}
}

func TestOutsideRepositoryListsToolEditsOnlyAfterTurnEnd(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "shell.txt"), []byte("x\n"), 0o600))
	h := newHarness(t)
	sess := h.store.Prepare("s2", session.PrepareOptions{Cwd: dir})
	sess.Append("turn/start", map[string]any{"turn": 1})
	h.write(t, sess, "made.txt", "hello\nworld\n")
	must(t, os.WriteFile(filepath.Join(dir, "shell.txt"), []byte("y\n"), 0o600))
	// No in-turn record: turn/end records instead (aborted / failed turns).
	sess.Append("turn/end", map[string]any{"turn": 1})
	h.svc.get("s2").settled()
	evs := changesEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("events = %d (warns %v)", len(evs), h.warns)
	}
	sum, _ := h.svc.Summary("s2", evs[0].Seq)
	if len(sum.Files) != 1 || sum.Files[0].Path != "made.txt" || sum.Files[0].Added != 2 || sum.Snapshot != nil {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestNoToolResultsAndSubagentsRecordNothing(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t)
	sess := h.store.Prepare("s3", session.PrepareOptions{Cwd: dir})
	sess.Append("turn/start", map[string]any{"turn": 1})
	h.svc.TurnStopping(context.Background(), "s3", 1)
	sess.Append("turn/end", map[string]any{"turn": 1})
	h.svc.get("s3").settled()
	if n := len(changesEvents(sess)); n != 0 {
		t.Fatalf("turn without tool results recorded %d events", n)
	}
	child := h.store.Prepare("s4", session.PrepareOptions{Cwd: dir, Origin: "subagent", DelegationDepth: 1})
	child.Append("turn/start", map[string]any{"turn": 1})
	if h.svc.get("s4") != nil {
		t.Fatal("subagent session must not be recorded")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotPluginUnload(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	_, err := ctx.Provide("sessions", store, nil)
	must(t, err)
	_, err = ctx.Provide("tools", tools.NewRuntime(ctx), nil)
	must(t, err)
	fiber, err := ctx.Plugin(Plugin(), nil)
	must(t, err)
	svc, ok := cordis.GetAs[*Service](ctx, ServiceName)
	if !ok || svc.env.storage == nil {
		t.Fatal("plugin not ready")
	}
	dir := svc.env.storage.dir.Name()
	sess := store.Prepare("unload", session.PrepareOptions{Cwd: t.TempDir()})
	sess.Append("turn/start", map[string]any{"turn": 1})
	must(t, fiber.Dispose())
	absent(t, dir)
	svc.Close()
}
func TestChangeFailureBoundaries(t *testing.T) {
	requireGit(t)
	for _, kind := range []string{"baseline", "end", "fallback", "unchanged", "no-tool"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			repo := t.TempDir()
			git(t, repo, "init", "-q")
			must(t, os.WriteFile(filepath.Join(repo, "tracked"), []byte("original"), 0600))
			git(t, repo, "add", ".")
			sparse := func() { git(t, repo, "update-index", "--skip-worktree", "tracked") }
			if kind == "baseline" || kind == "no-tool" {
				sparse()
			}
			s := h.store.Prepare("review", session.PrepareOptions{Cwd: repo})
			s.Append("turn/start", map[string]any{"turn": 1})
			r := h.svc.get(s.ID())
			r.settled()
			if kind == "end" || kind == "fallback" {
				sparse()
			}
			if kind != "no-tool" {
				s.Append("tool/result", map[string]any{"turn": 1, "callId": "sample"})
			}
			if kind != "fallback" {
				h.svc.TurnStopping(context.Background(), s.ID(), 1)
			}
			s.Append("turn/end", map[string]any{"turn": 1})
			r.settled()
			want := 1
			if kind == "no-tool" || kind == "unchanged" {
				want = 0
			}
			got := 0
			for _, e := range s.Events() {
				if e.Type == "workspace/changes-failed" {
					got++
					data := e.Data.(map[string]any)
					turn, _ := intOf(data["turn"])
					if turn != 1 || len(data) != 1 {
						t.Fatalf("unexpected notice: %v", data)
					}
				}
			}
			if got != want || len(changesEvents(s)) != 0 {
				t.Fatalf("failure notices %d want %d, events %v", got, want, s.Events())
			}
		})
	}
}

func TestReviewFileStatus(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	put := func(name, content string) { must(t, os.WriteFile(filepath.Join(repo, name), []byte(content), 0600)) }
	put("旧.md", "原内容\n")
	put("before.txt", strings.Repeat("same\n", 40))
	put("delete.bin", "\x00binary")
	put("modify.txt", "one\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	h := newHarness(t)
	sess := h.store.Prepare("review", session.PrepareOptions{Cwd: repo})
	sess.Append("turn/start", map[string]any{"turn": 1})
	h.write(t, sess, "modify.txt", "one\ntwo\n")
	must(t, os.Rename(filepath.Join(repo, "旧.md"), filepath.Join(repo, "新.md")))
	must(t, os.Remove(filepath.Join(repo, "before.txt")))
	must(t, os.Remove(filepath.Join(repo, "delete.bin")))
	put("after.txt", strings.Repeat("same\n", 40)+"extra\n")
	put("empty.txt", "")
	h.svc.TurnStopping(context.Background(), "review", 1)
	ev := changesEvents(sess)
	if len(ev) != 1 {
		t.Fatalf("events %v warnings %v", ev, h.warns)
	}
	s, ok := h.svc.Summary("review", ev[0].Seq)
	if !ok || len(s.Files) != 5 {
		t.Fatalf("%+v", s)
	}
	want := map[string]string{"新.md": "renamed", "after.txt": "renamed", "delete.bin": "deleted", "empty.txt": "added", "modify.txt": "modified"}
	for i, f := range s.Files {
		if f.Status != want[f.Display] || f.SameContent != (f.Display == "新.md") || f.OldDisplay != map[string]string{"新.md": "旧.md", "after.txt": "before.txt"}[f.Display] {
			t.Errorf("metadata %+v", f)
		}
		if f.Status == "renamed" {
			diff, err := h.svc.Diff(context.Background(), "review", ev[0].Seq, i)
			if err != nil || diff == nil || !diff.Before || !diff.After || (len(diff.Hunks) == 0) != f.SameContent {
				t.Errorf("diff %+v %v", diff, err)
			}
		}
	}
}
