package sessioncontroller

import (
	"os"
	"path/filepath"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/skill"
	skillfilesystem "go-harness/core/skill-filesystem"
)

func TestSessionSkillRPCIsolation(t *testing.T) {
	root := t.TempDir()
	reg := skill.NewRegistry()
	store := session.NewStore(cordis.New())
	sc := &Controller{sessions: store, index: newResumeIndex(nil, store), skills: reg}
	for _, id := range []string{"user", "startup", "live", "cold"} {
		cwd := filepath.Join(root, id)
		dir := filepath.Join(cwd, ".dsh", "skills")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "shared.md"), []byte("---\ndescription: "+id+"\n---\n"+id), 0600); err != nil {
			t.Fatal(err)
		}
		switch id {
		case "user":
			reg.Register(skillfilesystem.NewLocalProvider("user-dsh", dir))
		case "startup":
			reg.Register(skillfilesystem.NewRankedProvider("project-dsh", dir, 20))
		case "live":
			store.Restore(store.Prepare(id, session.PrepareOptions{Cwd: cwd}))
		case "cold":
			sc.index.headers[id] = session.Header{ID: id, Cwd: cwd}
		}
	}
	store.Restore(store.Prepare("relative", session.PrepareOptions{Cwd: "."}))
	store.Restore(store.Prepare("empty", session.PrepareOptions{}))
	for id, want := range map[string]string{"": "startup", "live": "live", "cold": "cold", "missing": "user", "relative": "user", "empty": "user"} {
		t.Run("session-"+id, func(t *testing.T) {
			t.Parallel()
			value, e := sc.handleSkillsList(nil, skillsListReq{SessionID: id})
			if e != nil {
				t.Fatal(e)
			}
			rows := value.(map[string]any)["skills"].([]map[string]any)
			if len(rows) != 1 || rows[0]["description"] != want {
				t.Fatal(rows)
			}
			value, e = sc.handleSkillsGet(nil, skillsGetReq{SessionID: id, Name: "shared"})
			if e != nil {
				t.Fatal(e)
			}
			def := value.(map[string]any)
			if def["content"] != want || filepath.Dir(rows[0]["path"].(string)) != def["resourceBase"] {
				t.Fatal(def)
			}
		})
	}
	t.Run("reload", func(t *testing.T) { t.Parallel(); reg.Reload() })
}
