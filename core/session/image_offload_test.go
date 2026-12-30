package session

import (
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
)

func imageBlock(id string) llm.ContentBlock {
	return llm.ContentBlock{Type: llm.BlockImage, AttachmentID: id, MediaType: "image/png", Bytes: 100}
}

func offloadedIDs(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockImage && b.Offloaded {
				out = append(out, b.AttachmentID)
			}
		}
	}
	return out
}

// TestOffloadOldestImagesSurface: decisions select the oldest retained
// input occurrences in request order (assistant output skipped, indexes
// counting already offloaded occurrences), Surface marks them for every
// later request, and a log rebuilt from disk keeps the marks.
func TestOffloadOldestImagesSurface(t *testing.T) {
	store := NewStore(cordis.New())
	s := store.Prepare("offload", PrepareOptions{})
	s.Append("user/message", llm.Message{ID: "u1", Role: llm.RoleUser, Content: []llm.ContentBlock{imageBlock("a"), llm.NewTextBlock("x"), imageBlock("b")}})
	s.Append("assistant/message", map[string]any{"message": llm.Message{ID: "m1", Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.NewTextBlock("ok")}}})
	s.Append("user/message", llm.Message{ID: "u2", Role: llm.RoleUser, Content: []llm.ContentBlock{imageBlock("c")}})

	if !s.HasRetainedInputImages() {
		t.Fatal("fresh images reported as none retained")
	}
	if !s.OffloadOldestImages(1) {
		t.Fatal("first offload made no progress")
	}
	if got := offloadedIDs(s.Surface()); len(got) != 1 || got[0] != "a" {
		t.Fatalf("after 1 = %v, want [a]", got)
	}
	// The next decision skips the already offloaded occurrence but still
	// counts it: b is image index 1 of u1.
	if !s.OffloadOldestImages(2) {
		t.Fatal("second offload made no progress")
	}
	if got := offloadedIDs(s.Surface()); len(got) != 3 {
		t.Fatalf("after 3 = %v, want [a b c]", got)
	}
	var last ImageOffloadData
	events := s.Events()
	if !decodeEvent(events[len(events)-1], &last) || len(last.Targets) != 2 || last.Targets[0].ImageIndexes[0] != 1 {
		t.Fatalf("second decision = %+v, want u1 index 1 then u2", last)
	}
	if s.HasRetainedInputImages() || s.OffloadOldestImages(1) {
		t.Fatal("nothing left to offload, yet progress reported")
	}
	if got := offloadedIDs(FromLog(s.Header(), s.Events()).Surface()); len(got) != 3 {
		t.Fatalf("rebuilt surface offloaded = %v, want all three", got)
	}
}
