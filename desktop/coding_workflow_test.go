package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/egoist/mygo/ui"
	workspacechanges "go-harness/deliverables/workspace-changes"
	"go-harness/tui/client"
)

func TestPreviewLinkResolvesRelativeWorkspacePaths(t *testing.T) {
	path, anchor, directory := previewLink(filepath.Join("docs", "guide.md"), "../src/sample%20file.go#L12")
	if path != filepath.Join("src", "sample file.go") || anchor != "L12" || directory {
		t.Fatalf("resolved link = %q, %q, directory=%v", path, anchor, directory)
	}
	path, _, directory = previewLink("docs/guide.md", "./examples/")
	if path != filepath.Join("docs", "examples") || !directory {
		t.Fatalf("resolved directory = %q, directory=%v", path, directory)
	}
	for _, dest := range []string{"https://example.com/a", "file://host/share/a", "//host/share/a", "javascript:alert(0)"} {
		if path, _, _ := previewLink("", dest); path != "" {
			t.Errorf("%q resolved to %q", dest, path)
		}
	}
}

func TestChangeSourceDefaultsToUnconfirmed(t *testing.T) {
	if got := changeSource(workspacechanges.ChangedFile{}); got != "来源未确认" {
		t.Fatal(got)
	}
	if got := changeSource(workspacechanges.ChangedFile{ToolVerified: true}); got != "已核验工具写入" {
		t.Fatal(got)
	}
}

func TestNativeDiffViewerUsesCompleteHunks(t *testing.T) {
	d := newDiffViewer(&workspacechanges.FileDiff{
		Kind: "text", Path: "sample.go", Before: true, After: true,
		Hunks: []workspacechanges.Hunk{
			{OldStart: 3, OldLines: 1, NewStart: 3, NewLines: 1, Lines: []string{"-const a = 1", "+const a = 2"}},
			{OldStart: 19, OldLines: 1, NewStart: 19, NewLines: 1, Lines: []string{"-const b = 3", "+const b = 4"}},
		},
	})
	if d.Editable || d.Old.String() != "const a = 1\nconst b = 3" || d.New.String() != "const a = 2\nconst b = 4" ||
		d.Old.Language() == nil || d.New.Language() == nil {
		t.Fatalf("unexpected diff buffers: %q, %q", d.Old.String(), d.New.String())
	}
}

func TestComposerAcceptsDroppedFileForCurrentSession(t *testing.T) {
	a := newDesktop(t.TempDir(), "")
	a.store = client.NewStore(nil, a.cwd)
	a.attachments = make(map[string][]draftAttachment)
	a.focusID = "B"
	conv := client.NewConversation("B")
	tester := ui.NewTester(func(c *ui.Context) { a.composer(c, conv) }, 800, 300)
	box, ok := tester.Find("消息输入")
	if !ok {
		t.Fatalf("input unavailable: %v", tester.Texts())
	}
	file := filepath.Join(a.cwd, "dropped.txt")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if !tester.DropFiles(box.X+box.W/2, box.Y+box.H+8, a.cwd, file, file, filepath.Join(a.cwd, "missing")) || a.status == "" {
		t.Fatal("card should receive the drop and report unavailable entries")
	}
	if !tester.DropFiles(box.X+box.W/2, box.Y+box.H/2, file) {
		t.Fatal("composer did not accept the drop")
	}
	if len(a.attachments["B"]) != 1 || a.attachments["B"][0].Path != file || len(a.attachments["A"]) != 0 {
		t.Fatalf("drop went to the wrong draft: %v", a.attachments)
	}
	if err := tester.Click("移除 dropped.txt"); err != nil {
		t.Fatal(err)
	}
	if len(a.attachments["B"]) != 0 {
		t.Fatalf("attachment stayed in the draft: %v", a.attachments)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("removing the draft attachment altered the original file: %v", err)
	}
}

func TestPromptPreparationRetainsReceiptAfterPartialFailure(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "要求.txt")
	second := filepath.Join(dir, "missing.txt")
	if err := os.WriteFile(first, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var uploads []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("sessionId") != "A" || r.Method != "POST" || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("unexpected upload request: %s %s", r.Method, r.URL.String())
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "fixture" {
			t.Errorf("upload payload: %q %v", body, err)
		}
		uploads = append(uploads, q.Get("name"))
		_, _ = fmt.Fprintf(w, `{"ok":true,"value":{"receiptId":"receipt-%d"}}`, len(uploads))
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(endpoint.Port())
	draft := []draftAttachment{{Path: first, Name: filepath.Base(first)}, {Path: second, Name: filepath.Base(second)}}
	receipts := map[string]string{}
	if _, err := preparePrompt(context.Background(), port, "A", "", draft, receipts); err == nil || receipts[first] != "receipt-1" {
		t.Fatalf("first attempt: %v %v", receipts, err)
	}
	if err := os.WriteFile(second, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	parts, err := preparePrompt(context.Background(), port, "A", "需求", draft, receipts)
	if err != nil || len(parts) != 3 || parts[0].Text != "需求" || parts[1].ReceiptID != "receipt-1" || parts[2].ReceiptID != "receipt-2" {
		t.Fatalf("prepared prompt: %+v %v", parts, err)
	}
	if !reflect.DeepEqual(uploads, []string{"要求.txt", "missing.txt"}) {
		t.Fatalf("uploads: %v", uploads)
	}
}

func TestWorkspaceReferencesKeepUnicodeAndSpacePaths(t *testing.T) {
	input := "请看 @源码/主 @other"
	start, query, ok := referenceAt(input, len([]rune("请看 @源码/主")))
	if !ok || start != 3 || query != "源码/主" {
		t.Fatalf("token: %d %q %v", start, query, ok)
	}
	got := referencedPaths("看 @src/main.go 和 @\"测试 项目/file.go\" @src/main.go")
	if !reflect.DeepEqual(got, []string{"src/main.go", "测试 项目/file.go"}) {
		t.Fatalf("paths: %v", got)
	}
}

func TestExportFileReplacesDestinationWithoutChangingSource(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "report.txt"), filepath.Join(dir, "copy.txt")
	for name, data := range map[string]string{src: "report", dst: "old"} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := exportFile(src, dst); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{src, dst} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "report" {
			t.Fatalf("%s: %q %v", path, data, err)
		}
	}
}

func TestClipboardImageSelection(t *testing.T) {
	dir := t.TempDir()
	jpg := filepath.Join(dir, "图 片.JPG")
	if !clipboardImages([]string{jpg, filepath.Join(dir, "screen.png")}) ||
		clipboardImages(nil) || clipboardImages([]string{"relative.png"}) || clipboardImages([]string{jpg, filepath.Join(dir, "main.go")}) {
		t.Fatal("only accept complete image file selections")
	}
}

func TestAttachmentTooltipDistinguishesSources(t *testing.T) {
	root := t.TempDir()
	item := draftAttachment{Name: "config.json", Path: filepath.Join(root, "src", "config.json")}
	if item.tooltip(root) != filepath.Join("src", item.Name) || item.tooltip(t.TempDir()) != item.Path {
		t.Fatal("missing source path")
	}
	item.Temp = true
	if item.tooltip(root) != item.Name {
		t.Fatal("temporary draft path exposed")
	}
}
func TestLatestChangeIsSessionScoped(t *testing.T) {
	c := client.NewConversation("a")
	c.ChangeSeq = 17
	c.ChangeFailureTurn = 4
	for _, tc := range []struct {
		k       changeKey
		seq     int64
		failure int
	}{
		{changeKey{"a", 10}, 17, 4}, {changeKey{"a", 17}, 0, 4}, {changeKey{"b", 10}, 0, 0},
	} {
		if seq, f := latestChange(c, tc.k); seq != tc.seq || f != tc.failure {
			t.Fatalf("%v => %d %d", tc.k, seq, f)
		}
	}
	c.ChangeFailureTurn = 0
	if seq, f := latestChange(c, changeKey{"a", 10}); seq != 17 || f != 0 {
		t.Fatal("newer change missing")
	}
}

func TestChangeReviewPosition(t *testing.T) {
	r := &changeReview{index: 2, restore: 250, diff: newDiffViewer(&workspacechanges.FileDiff{}), card: &changeCard{}}
	r.diff.Wrap = false
	r.returnToList()
	if r.diff != nil || r.rev != 1 || r.positions[2] != (reviewPosition{250, true}) {
		t.Fatalf("lost position %+v", r)
	}
	a := &desktop{}
	a.openDiff(r, -1)
	a.openDiff(r, 0)
	if r.rev != 1 || r.index != 2 {
		t.Fatal("out of range navigation changed review")
	}
	if changeLabel("") != "" || changeLabel("unknown") != "" || changeLabel("renamed") != "改名" {
		t.Fatal("status fallback")
	}
}
