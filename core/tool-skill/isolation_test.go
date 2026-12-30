package toolskill_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	skillfilesystem "go-harness/core/skill-filesystem"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

func TestSessionSkillIsolation(t *testing.T) {
	ctx, reg, rt := mount(t)
	a, b, user := t.TempDir(), t.TempDir(), t.TempDir()
	put := func(dir, name, marker, policy string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte("---\ndescription: "+marker+"-desc\n"+policy+"\n---\n"+marker+"-body"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ad := filepath.Join(a, ".dsh", "skills")
	bd := filepath.Join(b, ".dsh", "skills")
	put(user, "shared", "USER", "")
	put(user, "restricted", "UNRESTRICTED", "")
	put(ad, "shared", "A", "")
	put(ad, "audit", "A", "")
	put(ad, "only-a", "PRIVATE", "")
	put(bd, "audit", "B", "")
	put(filepath.Join(b, ".agents", "skills"), "audit", "LOWER", "")
	put(bd, "restricted", "MANUAL", "disable-model-invocation: true")
	put(bd, "automatic", "AUTO", "user-invocable: false")
	reg.Register(skillfilesystem.NewRankedProvider("user-dsh", user, 0))
	reg.Register(skillfilesystem.NewRankedProvider("project-dsh", ad, 20))
	store := session.NewStore(ctx)
	tool, _ := rt.Get("skill")
	lookup := func(sess *session.Session, name string) map[string]any {
		out, err := tool.Execute(nil, map[string]any{"name": name}, tools.RunContext{Session: sess})
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)
	}
	sess := store.Prepare("b", session.PrepareOptions{Cwd: b})
	sess.Append("user/message", map[string]any{
		"role":    "user",
		"source":  map[string]any{"kind": "user"},
		"content": []map[string]any{{"type": "text", "text": "/audit /shared /only-a /automatic /restricted"}},
	})
	req := &agent.RequestPayload{
		Agent: &stubAgent{id: "b", session: sess}, Turn: 1, Step: 1,
		Options: &llm.GenerateOptions{Messages: sess.Surface()},
	}
	if _, err := cordis.Waterfall(ctx, agent.RequestEvent, req, func() (any, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(req.Options.System); got != "<available_skills>\n- audit: B-desc\n- automatic: AUTO-desc\n- shared: USER-desc\n</available_skills>" {
		t.Errorf("catalog: %s", got)
	}
	raw, err := json.Marshal(req.Options.Messages)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, marker := range []string{"B-body", "USER-body", "MANUAL-body"} {
		if strings.Count(body, marker) != 1 {
			t.Errorf("missing or repeated %s in %s", marker, body)
		}
	}
	for _, marker := range []string{"A-body", "PRIVATE-body", "AUTO-body", "UNRESTRICTED-body", "LOWER-body"} {
		if strings.Contains(body, marker) {
			t.Errorf("unexpected %s", marker)
		}
	}
	if got := lookup(sess, "audit"); got["content"] != "B-body" || got["resourceBase"] != bd {
		t.Errorf("wrong project: %v", got)
	}
	if got := lookup(sess, "restricted"); got["code"] != "skill-not-model-invocable" {
		t.Errorf("model bypass: %v", got)
	}
	if got := lookup(sess, "automatic"); got["content"] != "AUTO-body" {
		t.Errorf("automatic: %v", got)
	}
	for _, s := range []*session.Session{
		nil, sess,
		store.Prepare("empty", session.PrepareOptions{}),
		store.Prepare("missing", session.PrepareOptions{Cwd: filepath.Join(b, "missing")}),
	} {
		if got := lookup(s, "only-a"); got["code"] != "skill-not-found" {
			t.Errorf("startup fallback: %v", got)
		}
		if got := lookup(s, "shared"); got["content"] != "USER-body" {
			t.Errorf("lost user skill: %v", got)
		}
	}
	if err := os.Remove(filepath.Join(bd, "audit.md")); err != nil {
		t.Fatal(err)
	}
	if got := lookup(sess, "audit"); got["content"] != "LOWER-body" {
		t.Fatal(got)
	}
	put(bd, "audit", "NEW", "")
	if got := lookup(sess, "audit"); got["content"] != "NEW-body" {
		t.Fatal(got)
	}

	// Concurrent agents share a runtime, never a mutable project catalog.
	for cwd, want := range map[string]string{a: "A-body", b: "NEW-body"} {
		current := store.Prepare(want, session.PrepareOptions{Cwd: cwd})
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			result, err := tool.Execute(nil, map[string]any{"name": "audit"}, tools.RunContext{Session: current})
			if err != nil || result.(map[string]any)["content"] != want {
				t.Fatalf("tool: %v %v", result, err)
			}
		})
	}
}
