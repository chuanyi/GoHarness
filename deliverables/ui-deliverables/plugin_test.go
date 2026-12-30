package uideliverables

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	workspacechanges "go-harness/deliverables/workspace-changes"
)

type fakeChanges struct{}

func (fakeChanges) Summary(id string, seq int64) (workspacechanges.Summary, bool) {
	if id != "s1" || seq != 7 {
		return workspacechanges.Summary{}, false
	}
	return workspacechanges.Summary{Turn: 2, Cwd: "/secret/cwd", Total: 1, Added: 3, Deleted: 1,
		Files: []workspacechanges.ChangedFile{{Path: "a.txt", Display: "a.txt", Added: 3, Deleted: 1}}}, true
}

func (fakeChanges) Diff(_ *http.Request, id string, seq int64, index int) (*workspacechanges.FileDiff, error) {
	if id != "s1" || seq != 7 || index != 0 {
		return nil, nil
	}
	return &workspacechanges.FileDiff{Kind: "binary", Path: "a.txt", Display: "a.txt"}, nil
}

func serve(t *testing.T, rt *Routes, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	path := target
	if i := strings.IndexByte(target, '?'); i >= 0 {
		path = target[:i]
	}
	h := rt.Handlers()[path]
	if h == nil {
		t.Fatalf("no route %s", path)
	}
	req := httptest.NewRequest(method, target, nil)
	req.Host = "127.0.0.1:3080"
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestDeliverablesRoutes(t *testing.T) {
	rt := &Routes{Changes: fakeChanges{}, DesktopAvailable: func() bool { return false }}
	for _, c := range []struct {
		method, target string
		status         int
		body           string
	}{
		{"GET", "/api/present.host", 200, `"available":false`},
		{"GET", "/api/changes.summary?sessionId=s1&seq=7", 200, `{"added":3,"deleted":1,"files":[{"path":"a.txt","display":"a.txt","added":3,"deleted":1}],"total":1,"turn":2}`},
		{"GET", "/api/changes.summary?sessionId=s1&seq=8", 404, "Change summary unavailable."},
		{"GET", "/api/changes.summary?sessionId=s1&seq=-1", 400, "Invalid change summary coordinates."},
		{"GET", "/api/changes.summary?seq=7", 400, "Invalid change summary coordinates."},
		{"POST", "/api/changes.summary?sessionId=s1&seq=7", 405, ""},
		{"GET", "/api/changes.diff?sessionId=s1&seq=7&index=0", 200, `{"display":"a.txt","kind":"binary","path":"a.txt"}`},
		{"GET", "/api/changes.diff?sessionId=s1&seq=7&index=1", 404, "Change comparison unavailable."},
		{"GET", "/api/changes.diff?sessionId=s1&seq=7", 400, "Invalid changed file coordinates."},
		{"POST", "/api/present.open?sessionId=s1&seq=3&index=0", 409, "Host desktop unavailable."},
		{"GET", "/api/present.open?sessionId=s1&seq=3&index=0&action=bogus", 400, "Invalid file action."},
		{"GET", "/api/present.open?sessionId=s1&seq=3", 400, "Invalid Presented file coordinates."},
		{"POST", "/api/changes.open?sessionId=s1&seq=7&index=0&action=reveal", 409, "Host desktop unavailable."},
	} {
		rec := serve(t, rt, c.method, c.target)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s %s = %d %q, want %d containing %q", c.method, c.target, rec.Code, rec.Body.String(), c.status, c.body)
		}
	}
	// The summary route keeps the Host working directory to itself.
	rec := serve(t, rt, "GET", "/api/changes.summary?sessionId=s1&seq=7")
	if strings.Contains(rec.Body.String(), "secret") || rec.Header().Get("cache-control") != "no-store" {
		t.Fatalf("summary leaked cwd or cacheable: %s %v", rec.Body.String(), rec.Header())
	}
	var host map[string]any
	_ = json.Unmarshal(serve(t, rt, "GET", "/api/present.host").Body.Bytes(), &host)
	if _, ok := host["name"].(string); !ok {
		t.Fatalf("present.host = %v", host)
	}
}

func TestDeliverablesRoutesTrustFence(t *testing.T) {
	rt := &Routes{Changes: fakeChanges{}, Authorize: func(*http.Request, string) bool { return false }}
	if rec := serve(t, rt, "GET", "/api/changes.summary?sessionId=s1&seq=7"); rec.Code != http.StatusForbidden {
		t.Fatalf("untrusted request = %d", rec.Code)
	}
}
