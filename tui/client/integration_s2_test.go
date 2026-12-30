package client_test

import (
	"os"
	"path/filepath"
	"testing"

	"go-harness/tui/client"
)

func attachedStore(t *testing.T, cwd string) *client.Store {
	t.Helper()
	host := bootTUITree(t)
	s := client.NewStore(host.Transport(), cwd)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.NewSession(nil)
	pump(t, s, "snapshot", func() bool { return s.Conv != nil && s.Conv.Header.ID != "" })
	return s
}

func commandRow(s *client.Store, text string) *client.Item {
	for _, it := range s.Conv.Items {
		if it.Kind == client.ItemCommand && it.Text == text {
			return it
		}
	}
	return nil
}

func TestStoreCommandsDriveModes(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	pump(t, s, "command catalog", func() bool {
		names := map[string]bool{}
		for _, c := range s.Commands {
			names[c.Name] = true
		}
		return names["plan"] && names["permission"] && names["compact"]
	})

	s.Execute("/permission danger-full-access")
	pump(t, s, "permission projection", func() bool {
		row := commandRow(s, "/permission danger-full-access")
		return s.Conv.Permission.CurrentValue == "danger-full-access" && row != nil && row.Detail != ""
	})

	s.Execute("/plan")
	pump(t, s, "plan projection", func() bool { return s.Conv.Plan.Active })

	s.Execute("/plan off")
	pump(t, s, "plan off", func() bool { return !s.Conv.Plan.Active && !s.Conv.Plan.Pending })

	s.Execute("/no-such-command")
	pump(t, s, "unknown command row", func() bool {
		for _, it := range s.Conv.Items {
			if it.Kind == client.ItemError && it.Text == "Unknown command: /no-such-command" {
				return true
			}
		}
		return false
	})
}

func TestStorePlanReviewRoundTrip(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	s.Execute("/plan")
	pump(t, s, "plan on", func() bool { return s.Conv.Plan.Active })
	s.Prompt(`mocktool exit_plan_mode {"plan":"# Plan\n1. write the code\n2. run the tests"}`)
	pump(t, s, "plan review ask", func() bool { return s.CurrentAsk() != nil })
	ask := s.CurrentAsk()
	if ask.Kind != client.AskQuestion || len(ask.Questions) != 1 || ask.Questions[0].Intent == nil || ask.Questions[0].Intent.Kind != "plan-review" {
		t.Fatalf("ask = %+v", ask)
	}
	q := ask.Questions[0]
	s.AnswerQuestions(ask, []client.QuestionAnswer{{ID: q.ID, Selected: []string{q.Intent.Approve}}})
	pump(t, s, "plan approved", func() bool { return !s.Conv.Plan.Active && !s.Conv.Running })
}

func TestStoreFileReferences(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := attachedStore(t, cwd)
	var got []client.FileCandidate
	pump(t, s, "file candidates", func() bool {
		c, ok := s.Files("ma")
		got = c
		return ok
	})
	found := false
	for _, c := range got {
		found = found || c.Path == "main.go"
	}
	if !found {
		t.Fatalf("candidates = %+v", got)
	}
}
