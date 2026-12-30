package shell

import (
	"path/filepath"
	"strings"
)

// CanonicalWorkdir resolves workdir against baseCwd and returns an
// absolute path. Rules:
//   - empty workdir ⇒ baseCwd (canonical)
//   - absolute workdir ⇒ filepath.Clean (preserve verbatim)
//   - relative workdir ⇒ baseCwd + workdir, joined and cleaned
//
// baseCwd should itself be absolute; if not, filepath.Abs promotes it.
func CanonicalWorkdir(workdir, baseCwd string) string {
	if strings.TrimSpace(workdir) == "" {
		return absPath(baseCwd)
	}
	if filepath.IsAbs(workdir) {
		return filepath.Clean(workdir)
	}
	if baseCwd == "" {
		return absPath(workdir)
	}
	return filepath.Clean(filepath.Join(absPath(baseCwd), workdir))
}

func absPath(p string) string {
	if p == "" {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}
