package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFileBlockWireShape(t *testing.T) {
	b := NewFileBlock("sha256:"+strings.Repeat("ab", 32), "a.txt", 3)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"file","attachment":{"attachmentId":"sha256:` + strings.Repeat("ab", 32) + `","name":"a.txt","bytes":3}}`
	if string(raw) != want {
		t.Fatalf("wire = %s\nwant %s", raw, want)
	}
	var back ContentBlock
	if err := json.Unmarshal(raw, &back); err != nil || back.Type != BlockFile || back.AttachmentID != b.AttachmentID || back.Name != "a.txt" || back.Bytes != 3 {
		t.Fatalf("round trip = %+v err=%v", back, err)
	}
}

func TestProjectFilesToText(t *testing.T) {
	id := "sha256:" + strings.Repeat("0123456789abcdef", 4)
	plain := []Message{NewMessage(RoleUser, []ContentBlock{NewTextBlock("hi")}, Source{Kind: SourceUser})}
	if got := ProjectFilesToText(plain, nil); &got[0] != &plain[0] {
		t.Fatal("messages without files were copied")
	}
	msgs := append(plain, NewMessage(RoleUser, []ContentBlock{NewTextBlock("see"), NewFileBlock(id, "a.txt", 3)}, Source{Kind: SourceUser}))
	out := ProjectFilesToText(msgs, func(gotID, name string, bytes int) (string, bool) {
		return `/att/files/01/x/a.txt`, gotID == id && name == "a.txt" && bytes == 3
	})
	text := out[1].Content[1].Text
	if out[1].Content[1].Type != BlockText || !strings.Contains(text, `File "a.txt" (3 bytes, sha256:01234567): verbatim read-only copy saved at "/att/files/01/x/a.txt"`) {
		t.Fatalf("handle = %q", text)
	}
	if msgs[1].Content[1].Type != BlockFile {
		t.Fatal("projection mutated the durable message")
	}
	unresolved := ProjectFilesToText(msgs, nil)
	if !strings.Contains(unresolved[1].Content[1].Text, "cannot access a readable path") {
		t.Fatalf("unresolved handle = %q", unresolved[1].Content[1].Text)
	}
}
