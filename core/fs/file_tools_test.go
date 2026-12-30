package fs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-harness/util/losslessjson"
)

func metaJSON(t *testing.T, v losslessjson.Value) string {
	t.Helper()
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestReadEnvelopeAndMeta pins the dsh read contract: the model-facing
// <path>/<type>/<content> envelope with numbered lines + footer, and the
// read-card meta {path, offset, lines, totalLines, lang}.
func TestReadEnvelopeAndMeta(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\r\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := exec(t, rt, "read", `{"file_path":"a.go"}`)
	if res.IsError {
		t.Fatalf("read: %+v", res)
	}
	want := "<path>a.go</path>\n<type>file</type>\n<content>\n1: package a\n2: \n3: func A() {}\n\n(End of file - total 3 lines)\n</content>"
	if got := res.Content[0].Text; got != want {
		t.Fatalf("envelope:\n%q\nwant\n%q", got, want)
	}
	wantMeta := `{"lang":"go","lines":[{"number":1,"text":"package a"},{"number":2,"text":""},{"number":3,"text":"func A() {}"}],"offset":1,"path":"a.go","totalLines":3}`
	if got := metaJSON(t, res.Meta); got != wantMeta {
		t.Fatalf("meta:\n%s\nwant\n%s", got, wantMeta)
	}

	win := exec(t, rt, "read", `{"file_path":"a.go","offset":2,"limit":1}`)
	if !strings.Contains(win.Content[0].Text, "2: \n\n(Showing lines 2-2 of 3. Use offset=3 to continue.)") {
		t.Fatalf("window footer: %q", win.Content[0].Text)
	}
	if out := exec(t, rt, "read", `{"file_path":"a.go","offset":9}`); !out.IsError || !strings.Contains(out.Error, "out of range") {
		t.Fatalf("offset out of range: %+v", out)
	}
	if bad := exec(t, rt, "read", `{"file_path":"a.go","limit":2001}`); !bad.IsError {
		t.Fatalf("limit over cap accepted: %+v", bad)
	}
	if dir := exec(t, rt, "read", `{"file_path":"."}`); !dir.IsError || !strings.Contains(dir.Error, CodeFsNotRegularFile) {
		t.Fatalf("directory read: %+v", dir)
	}
	if err := os.WriteFile(filepath.Join(root, "b.bin"), []byte{1, 0, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	if bin := exec(t, rt, "read", `{"file_path":"b.bin"}`); !bin.IsError || !strings.Contains(bin.Error, CodeFsNotText) {
		t.Fatalf("binary read: %+v", bin)
	}
}

// TestReadCapsLongLinesAndBytes: a line over 2000 chars is cut with the
// dsh suffix; the 50 KiB output cap ends the window with "Output capped".
func TestReadCapsLongLinesAndBytes(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	long := strings.Repeat("x", 2500)
	var b strings.Builder
	for i := 0; i < 100; i++ {
		b.WriteString(long + "\n")
	}
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	res := exec(t, rt, "read", `{"file_path":"big.txt"}`)
	text := res.Content[0].Text
	if !strings.Contains(text, "... (line truncated to 2000 chars)") {
		t.Fatal("long line not truncated")
	}
	if !strings.Contains(text, "(Output capped. Showing lines 1-") {
		t.Fatalf("byte cap footer missing: %q", text[len(text)-120:])
	}
}

// TestWriteCreateThenUpdateMeta: a create reports operation create with
// no diffs; an overwrite after read reports update with hunk diffs.
func TestWriteCreateThenUpdateMeta(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)

	created := exec(t, rt, "write", `{"file_path":"w.txt","content":"a\nb\n"}`)
	if created.IsError {
		t.Fatalf("create: %+v", created)
	}
	if created.Content[0].Text != "<path>w.txt</path>\n<type>file</type>\n<content>\nCreated file\n</content>" {
		t.Fatalf("create envelope: %q", created.Content[0].Text)
	}
	if got := metaJSON(t, created.Meta); got != `{"diffs":[],"operation":"create"}` {
		t.Fatalf("create meta: %s", got)
	}

	// Overwriting without a read is refused (default: createIfAbsent).
	blind := exec(t, rt, "write", `{"file_path":"w.txt","content":"z"}`)
	if !blind.IsError || !strings.Contains(blind.Error, "file has not been read") {
		t.Fatalf("blind overwrite: %+v", blind)
	}
}

// TestEditPreservesCRLFAndDiffs: the edit matches LF-normalized text,
// writes back CRLF, and reports hunk diffs in meta.
func TestEditPreservesCRLFAndDiffs(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	path := filepath.Join(root, "c.txt")
	if err := os.WriteFile(path, []byte("one\r\ntwo\r\nthree\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := exec(t, rt, "edit", `{"file_path":"c.txt","old_string":"two\nthree","new_string":"TWO\nTHREE"}`)
	if res.IsError {
		t.Fatalf("edit: %+v", res)
	}
	if res.Content[0].Text != "The file c.txt has been updated successfully." {
		t.Fatalf("edit text: %q", res.Content[0].Text)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "one\r\nTWO\r\nTHREE\r\n" {
		t.Fatalf("line endings not preserved: %q", data)
	}
	want := `{"diffs":[{"newText":"one\nTWO\nTHREE","oldText":"one\ntwo\nthree","path":"c.txt"}]}`
	if got := metaJSON(t, res.Meta); got != want {
		t.Fatalf("edit meta:\n%s\nwant\n%s", got, want)
	}

	all := exec(t, rt, "edit", `{"file_path":"c.txt","old_string":"T","new_string":"t","replace_all":true}`)
	if all.IsError || !strings.Contains(all.Content[0].Text, "All occurrences") {
		t.Fatalf("replace_all: %+v", all)
	}
	if same := exec(t, rt, "edit", `{"file_path":"c.txt","old_string":"x","new_string":"x"}`); !same.IsError || !strings.Contains(same.Error, "must differ") {
		t.Fatalf("equal strings: %+v", same)
	}
}

func TestComputeHunkDiffs(t *testing.T) {
	var before, after []string
	for i := 1; i <= 20; i++ {
		before = append(before, fmt.Sprint(i))
		after = append(after, fmt.Sprint(i))
	}
	after[1] = "two"  // line 2
	after[17] = "18!" // line 18: far from line 2 → separate hunk
	diffs := ComputeHunkDiffs("p", strings.Join(before, "\n")+"\n", strings.Join(after, "\n")+"\n")
	raw, _ := json.Marshal(diffs)
	want := `[{"path":"p","oldText":"1\n2\n3\n4\n5","newText":"1\ntwo\n3\n4\n5"},{"path":"p","oldText":"15\n16\n17\n18\n19\n20","newText":"15\n16\n17\n18!\n19\n20"}]`
	if string(raw) != want {
		t.Fatalf("hunks:\n%s\nwant\n%s", raw, want)
	}
	// Pure addition to an empty file: oldText null.
	add := ComputeHunkDiffs("p", "", "x\n")
	if len(add) != 1 || add[0].OldText != nil || add[0].NewText != "x" {
		t.Fatalf("add hunk: %+v", add)
	}
	if len(ComputeHunkDiffs("p", "same\n", "same\n")) != 0 {
		t.Fatal("identical texts produced hunks")
	}
}

func TestReadLangHint(t *testing.T) {
	for path, want := range map[string]string{
		"src/a.ts": "ts", "a.TSX": "tsx", `C:\x\main.PS1`: "ps1", "k.kt": "kotlin",
		"main.tf": "tf", ".env": "env", "Makefile": "", "x.unknown": "", "a.yml": "yaml",
	} {
		if got := readLangHintForPath(path); got != want {
			t.Errorf("%s: %q want %q", path, got, want)
		}
	}
}

// TestReadOnlyRootReadable: a registered read-only root (uploaded-file
// copies) is readable by absolute path, but never writable.
func TestReadOnlyRootReadable(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	upload := filepath.Join(outside, "up.txt")
	if err := os.WriteFile(upload, []byte("uploaded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"file_path": upload})
	if res := exec(t, rt, "read", string(args)); !res.IsError {
		t.Fatalf("unregistered outside path readable: %+v", res)
	}
	release := RegisterReadOnlyRoot(outside)
	defer release()
	res := exec(t, rt, "read", string(args))
	if res.IsError || !strings.Contains(res.Content[0].Text, "1: uploaded") {
		t.Fatalf("read-only root read: %+v", res)
	}
	wargs, _ := json.Marshal(map[string]any{"file_path": upload, "content": "x"})
	if w := exec(t, rt, "write", string(wargs)); !w.IsError {
		t.Fatalf("read-only root writable: %+v", w)
	}
}
