package client_test

import (
	"testing"

	"go-harness/tui/client"
)

func TestStoreSwitchesFocusWhileQuestionIsPending(t *testing.T) {
	host := bootTUITree(t)
	store := client.NewStore(host.Transport(), t.TempDir())
	store.SkipChildFollow = true
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	open := func(path string) string {
		t.Helper()
		result := errPending
		store.NewSessionIn(path, "", func(err error) { result = err })
		pump(t, store, "create desktop session", func() bool { return result != errPending })
		if result != nil {
			t.Fatal(result)
		}
		id := store.Conv.ID
		pump(t, store, "desktop session snapshot", func() bool { return store.Conv.Header.ID == id })
		return id
	}

	first := open(t.TempDir())
	store.Prompt(`mocktool ask_user_question {"questions":[{"id":"choice","question":"Choose","options":[{"label":"Continue"}]}]}`)
	pump(t, store, "question pending", func() bool { return store.CurrentAsk() != nil })
	ask := store.CurrentAsk()
	if ask.AgentID != first {
		t.Fatalf("ask belongs to %q, want %q", ask.AgentID, first)
	}

	store.Detach()
	second := open(t.TempDir())
	if second == first || store.CurrentAsk() != ask {
		t.Fatalf("second=%q first=%q pending=%v", second, first, store.CurrentAsk())
	}
	if err := store.Attach(first); err != nil {
		t.Fatal(err)
	}
	pump(t, store, "return to first session", func() bool { return store.Conv.Header.ID == first })
	answered := errPending
	store.ResolveAsk(ask, map[string]any{
		"answers": []client.QuestionAnswer{{ID: "choice", Selected: []string{"Continue"}}},
	}, func(err error) { answered = err })
	pump(t, store, "answer delivered and turn finished", func() bool {
		return answered != errPending && !store.Conv.Running && lastOf(store, client.ItemAssistant) != nil
	})
	if answered != nil || store.CurrentAsk() != nil {
		t.Fatalf("answer=%v pending=%v", answered, store.CurrentAsk())
	}
}
