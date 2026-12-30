package toolpresent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/tools"
)

type rig struct {
	store *session.Store
	rt    *tools.ToolRuntime
}

func newRig(t *testing.T, maxFiles int) rig {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{Name: "sessions", Apply: func(c *cordis.Context, _ any) error {
		_, err := c.Provide("sessions", store, nil)
		return err
	}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	proj, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if _, err := proj.Register(agentloop.TurnBoundaryProjectionDefinitionForTest()); err != nil {
		t.Fatal(err)
	}
	rt := tools.NewRuntime(ctx)
	tool := New(maxFiles, proj)
	if _, err := cordis.On(ctx, tools.ResultEvent, tool.onResult); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Register(tool.Definition()); err != nil {
		t.Fatal(err)
	}
	return rig{store: store, rt: rt}
}

func (r rig) present(sess *session.Session, callID string, files ...map[string]any) tools.ExecutionResult {
	list := make([]any, len(files))
	for i, f := range files {
		list[i] = f
	}
	res, _ := r.rt.Execute(tools.ExecutionInput{CallID: callID, Name: ToolName, Session: sess, AgentID: sess.ID(), Arguments: map[string]any{"files": list}})
	return res
}

func presentedEvents(sess *session.Session) []session.Event {
	var out []session.Event
	for _, ev := range sess.Events() {
		if ev.Type == "deliverables/presented" {
			out = append(out, ev)
		}
	}
	return out
}

func TestPresentRecordsDeclaredFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.docx"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, 8)
	sess := r.store.Prepare("p1", session.PrepareOptions{Cwd: dir})
	sess.Append("turn/start", map[string]any{"turn": 2})
	res := r.present(sess, "call-1", map[string]any{"path": "report.docx", "description": "Quarterly report"})
	if res.IsError {
		t.Fatalf("present failed: %s", res.Error)
	}
	if got := res.Content[0].Text; got != "Presented report.docx" {
		t.Fatalf("render = %q", got)
	}
	evs := presentedEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("events = %d", len(evs))
	}
	data := evs[0].Data.(map[string]any)
	files := data["files"].([]any)
	f := files[0].(map[string]any)
	if data["callId"] != "call-1" || f["path"] != "report.docx" || f["description"] != "Quarterly report" {
		t.Fatalf("event data = %v", data)
	}
	if turn, _ := data["turn"].(int); turn != 2 {
		if n, ok := data["turn"].(interface{ Int64() (int64, error) }); !ok {
			t.Fatalf("turn = %#v", data["turn"])
		} else if v, _ := n.Int64(); v != 2 {
			t.Fatalf("turn = %v", v)
		}
	}
}

func TestPresentFailuresRecordNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, 2)
	sess := r.store.Prepare("p2", session.PrepareOptions{Cwd: dir})
	if res := r.present(sess, "c0", map[string]any{"path": "x"}); !res.IsError || !strings.Contains(res.Error, "open turn") {
		t.Fatalf("closed turn: %+v", res)
	}
	sess.Append("turn/start", map[string]any{"turn": 1})
	for _, c := range []struct {
		files []map[string]any
		want  string
	}{
		{nil, "accepts 1 to 2 files"},
		{[]map[string]any{{"path": "a"}, {"path": "b"}, {"path": "c"}}, "accepts 1 to 2 files"},
		{[]map[string]any{{"path": "  "}}, "non-empty file path"},
		{[]map[string]any{{"path": "missing.txt"}}, "file not found. Check the path"},
		{[]map[string]any{{"path": "folder"}}, "not a regular file"},
	} {
		if res := r.present(sess, "c", c.files...); !res.IsError || !strings.Contains(res.Error, c.want) {
			t.Fatalf("%v: %+v", c.files, res)
		}
	}
	if n := len(presentedEvents(sess)); n != 0 {
		t.Fatalf("failed calls appended %d events", n)
	}
}
