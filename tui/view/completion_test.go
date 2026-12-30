package view

import (
	"encoding/json"
	"testing"
	"time"

	"go-harness/tui/client"
)

// fakeTransport answers fileReferences.list; everything else is a no-op.
type fakeTransport struct{}

func (fakeTransport) Call(method string, req, out any) error {
	if method == "fileReferences.list" {
		raw, _ := json.Marshal([]client.FileCandidate{{Path: "main.go", Kind: "file"}, {Path: "pkg", Kind: "directory"}})
		return json.Unmarshal(raw, out)
	}
	return nil
}
func (fakeTransport) Open(string, any) (client.Stream, error)           { return nil, nil }
func (fakeTransport) Events() (<-chan client.EventFrame, func(), error) { return nil, func() {}, nil }
func (fakeTransport) Answer(string, any) error                          { return nil }
func (fakeTransport) Has(string) bool                                   { return true }

func TestSlashCompletions(t *testing.T) {
	r := newTestRoot(client.NewConversation("s1"))
	r.store.Commands = []client.CommandInfo{{Name: "plan", Description: "Enter or leave plan mode", Input: &struct {
		Hint string `json:"hint"`
	}{Hint: "[off|message]"}}, {Name: "compact", Description: "Compact"}}

	r.composer.SetText("/")
	if got := r.completions(); len(got) != maxCompletions {
		t.Fatalf("completions = %+v", got)
	}
	r.composer.SetText("/ren")
	if got := r.completions(); len(got) != 1 || got[0].Insert != "/rename " || got[0].Submit {
		t.Fatalf("/ren → %+v", got)
	}
	r.composer.SetText("/pl")
	got := r.completions()
	if len(got) != 1 || got[0].Label != "/plan [off|message]" || got[0].Insert != "/plan " || got[0].Submit {
		t.Fatalf("/pl → %+v", got)
	}
	r.acceptCompletion(got[0], false)
	if r.composer.Text() != "/plan " || len(r.completions()) != 0 {
		t.Fatalf("after accept: %q menu=%v", r.composer.Text(), r.completions())
	}
}

func TestAtFileCompletions(t *testing.T) {
	st := client.NewStore(fakeTransport{}, ".")
	st.Conv = client.NewConversation("s1")
	r := NewRoot(st, Options{})
	r.composer.SetText("look at @ma")
	if got := r.completions(); len(got) != 0 {
		t.Fatalf("expected loading, got %+v", got)
	}
	select {
	case u := <-st.Updates():
		st.Handle(u)
	case <-time.After(2 * time.Second):
		t.Fatal("no file lookup completion")
	}
	got := r.completions()
	if len(got) != 2 || got[0].Insert != "look at @main.go " || got[1].Label != "@pkg/" {
		t.Fatalf("@ completions = %+v", got)
	}
}
