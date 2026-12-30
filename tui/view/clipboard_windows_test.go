//go:build windows

package view

import (
	"os/exec"
	"strings"
	"testing"
)

// TestNativeClipboardRoundTrip writes the real clipboard and reads it back
// through PowerShell (CRLF line ends, CJK intact).
func TestNativeClipboardRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the real clipboard")
	}
	want := "复制测试 line1\nline2"
	if err := nativeClipboard(want); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"[Console]::OutputEncoding=[Text.Encoding]::UTF8; Get-Clipboard -Raw").Output()
	if err != nil {
		t.Skipf("powershell unavailable: %v", err)
	}
	got := strings.TrimRight(string(out), "\r\n")
	if got != "复制测试 line1\r\nline2" {
		t.Fatalf("clipboard = %q", got)
	}
}
