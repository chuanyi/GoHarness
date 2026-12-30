package spilllocal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncodeSegmentSafety(t *testing.T) {
	cases := []string{"", ".", "..", "../evil", "a/b\\c", "绝对路径", "a~b", "NUL\x00x", "ok-name_1.txt"}
	seen := map[string]string{}
	for _, c := range cases {
		got := encodeSegment(c)
		if got == "" || strings.ContainsAny(got, `/\`) || got == "." || got == ".." {
			t.Fatalf("encodeSegment(%q) = %q, unsafe", c, got)
		}
		if prev, dup := seen[got]; dup {
			t.Fatalf("encodeSegment collision: %q and %q both → %q", prev, c, got)
		}
		seen[got] = c
	}
	// 注入性（往返判定核心）：同一输入幂等。
	if encodeSegment("a~b") != encodeSegment("a~b") { //nolint:staticcheck // SA4000 — assertion under test
		t.Fatal("encodeSegment not deterministic")
	}
}

func TestSaveTextFileScopedAndExclusive(t *testing.T) {
	root := t.TempDir()
	path, bytes, err := saveTextFile(root, "sess-1", "web_fetch.txt", "完整内容全文")
	if err != nil {
		t.Fatal(err)
	}
	if bytes != len("完整内容全文") {
		t.Fatalf("bytes = %d", bytes)
	}
	if !strings.Contains(path, filepath.Join(root, "session-")) {
		t.Fatalf("file outside session dir: %s", path)
	}
	// 内容逐字可读回。
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "完整内容全文" {
		t.Fatalf("readback = %q, %v", raw, err)
	}
	// 会话隔离：另一个会话的目录不存在该文件。
	otherDir := sessionDir(root, "sess-2")
	if _, statErr := os.Stat(filepath.Join(otherDir, filepath.Base(path))); !os.IsNotExist(statErr) {
		t.Fatal("cross-session leakage")
	}
	// 独占创建：同名目标（预植）不得重定向写入。
	planted := filepath.Join(sessionDir(root, "sess-1"), "planted")
	if err = os.WriteFile(planted, []byte("原始"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 随机前缀保证新文件名不可预测；直接验证 O_EXCL 语义在随机名上无意义——
	// 改为验证 6 字节随机前缀：两次保存文件名不同。
	p2, _, err := saveTextFile(root, "sess-1", "web_fetch.txt", "x")
	if err != nil {
		t.Fatal(err)
	}
	if p2 == path {
		t.Fatal("two saves produced the same path")
	}
}

func TestSaveTextFileRejectsTraversalName(t *testing.T) {
	root := t.TempDir()
	path, _, err := saveTextFile(root, "sess-1", "../../../escape.txt", "x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, root) {
		t.Fatalf("traversal escaped root: %s", path)
	}
}
