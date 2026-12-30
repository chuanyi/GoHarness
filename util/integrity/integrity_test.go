package integrity

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A normally started test binary runs at Medium or above.
func TestBelowMediumFalseForNormalProcess(t *testing.T) {
	if low, rid := BelowMedium(); low {
		t.Fatalf("test process reported below Medium (rid=%#x)", rid)
	}
}

// An executable carrying a Low mandatory label starts at Low integrity
// and must be detected (the myworkspace/go-harness.exe case).
func TestBelowMediumDetectsLowLabeledExecutable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("mandatory labels are Windows-only")
	}
	if os.Getenv("INTEGRITY_CHILD") == "1" {
		if low, _ := BelowMedium(); !low {
			os.Exit(3)
		}
		os.Exit(0)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "low.test.exe")
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("icacls", exe, "/setintegritylevel", "L").CombinedOutput(); err != nil {
		t.Skipf("cannot label executable: %v %s", err, strings.TrimSpace(string(out)))
	}
	cmd := exec.Command(exe, "-test.run", "^TestBelowMediumDetectsLowLabeledExecutable$")
	cmd.Env = append(os.Environ(), "INTEGRITY_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Low-labeled child not detected as below Medium: %v\n%s", err, out)
	}
}
