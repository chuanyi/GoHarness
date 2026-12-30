package fs

import (
	"path/filepath"
	"strings"
	"sync"
)

// Read-only roots (dsh fs readonly roots): host directories outside every
// workspace that the read tool may still open — the attachment store's
// verbatim upload copies, whose paths the model is handed in file-block
// handle text. Writes and edits never consult them.
var (
	readOnlyMu    sync.RWMutex
	readOnlyRoots = map[string]int{}
)

// RegisterReadOnlyRoot allows reads under dir until the returned
// disposer runs.
func RegisterReadOnlyRoot(dir string) func() {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	readOnlyMu.Lock()
	readOnlyRoots[abs]++
	readOnlyMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			readOnlyMu.Lock()
			if readOnlyRoots[abs]--; readOnlyRoots[abs] <= 0 {
				delete(readOnlyRoots, abs)
			}
			readOnlyMu.Unlock()
		})
	}
}

// readOnlyTarget maps an absolute path under a registered read-only root
// to its target (display path = the absolute path), or false.
func readOnlyTarget(path string) (FsTarget, bool) {
	if !filepath.IsAbs(path) {
		return FsTarget{}, false
	}
	abs := filepath.Clean(path)
	readOnlyMu.RLock()
	defer readOnlyMu.RUnlock()
	for root := range readOnlyRoots {
		rel, err := filepath.Rel(root, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return FsTarget{TargetKey: abs, DisplayPath: abs}, true
		}
	}
	return FsTarget{}, false
}
