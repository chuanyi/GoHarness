package sessioncontroller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	gateway "go-harness/host/typert/gateway"
)

type createWorkspaces struct {
	gateway.WorkspaceBackend
	roots, owners map[string]string
}

func (w *createWorkspaces) WorkspacePath(id string) (string, bool) {
	p, ok := w.roots[id]
	return p, ok
}
func (w *createWorkspaces) WorkspaceOfSession(id string) (string, bool) {
	owner, ok := w.owners[id]
	return owner, ok
}
func (w *createWorkspaces) AttachSession(owner, id string) { w.owners[id] = owner }

func TestSessionCreateWorkspaceCwd(t *testing.T) {
	_, sc, _, _ := setupUpdateQueueTest(t)
	a, b := t.TempDir(), t.TempDir()
	sub := filepath.Join(b, "src")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	w := &createWorkspaces{roots: map[string]string{"A": a, "B": b, "gone": filepath.Join(a, "gone")}, owners: map[string]string{}}
	sc.workspaces = w
	sc.registerMethods()
	create := func(id, workspace, cwd string) *gateway.RpcError {
		t.Helper()
		raw, err := json.Marshal(sessionCreateReq{SessionID: id, WorkspaceID: workspace, Cwd: cwd})
		if err != nil {
			t.Fatal(err)
		}
		_, rpcErr := sc.gateway.Invoke("session.create", raw)
		return rpcErr
	}
	host, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, workspace, cwd, want string }{
		{"dot", "B", ".", b}, {"root", "A", "", a}, {"sub", "B", "src", sub}, {"absolute", "B", sub, sub},
		{"external", "A", b, b}, {"default", "", "", host}, {"unscoped", "", "./", host},
		{"invalid", "unknown", ".", ""}, {"gone", "gone", "", ""}, {"missing", "B", "missing", ""}, {"file", "B", "file", ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			rpcErr := create(tc.id, tc.workspace, tc.cwd)
			sess, ok := sc.sessions.Get(tc.id)
			owner, bound := w.WorkspaceOfSession(tc.id)
			if tc.want == "" {
				if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest || ok || bound {
					t.Fatalf("error=%v session=%v bound=%v", rpcErr, ok, bound)
				}
				return
			}
			if rpcErr != nil || !ok || owner != tc.workspace {
				t.Fatalf("error=%v session=%v owner=%q", rpcErr, ok, owner)
			}
			if got := sess.Header().Cwd; got != tc.want {
				t.Errorf("header cwd=%q, want %q", got, tc.want)
			}
		})
	}
	if create("dot", "A", ".") == nil || w.owners["dot"] != "B" {
		t.Error("rebound an existing session")
	}
	// TUI consumers parse the entire suffix as digits. Two otherwise identical
	// creation requests must not reopen the same session.
	pattern := regexp.MustCompile("^web-[0-9]+$")
	seen := map[string]bool{}
	for range 2 {
		raw, e := sc.gateway.Invoke("session.create", json.RawMessage(`{"workspaceId":"B","cwd":"."}`))
		if e != nil {
			t.Fatal(e)
		}
		var result struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		id := result.SessionID
		if !pattern.MatchString(id) || seen[id] || w.owners[id] != "B" {
			t.Fatalf("generated session %q", id)
		}
		seen[id] = true
	}
	sc.agents = nil
	if create("failed", "A", ".") == nil || w.owners["failed"] != "" {
		t.Error("agent failure left a workspace binding")
	}
}
