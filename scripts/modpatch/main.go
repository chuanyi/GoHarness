// Command modpatch applies build-time source patches to pinned dependency
// versions without forking them (patch-package style). The repo's go.mod is
// never touched: patched copies land under build/modpatch/ and an alternate
// modfile (build/go.patched.mod + .sum) replaces each patched module, for
// use as `go build -modfile=build/go.patched.mod`.
//
//	go run ./scripts/modpatch [patches/*.patch ...]   (default: all of patches/)
//
// Patch file format (lines starting with # outside edit blocks are comments):
//
//	=== module <module path> <exact version>
//	=== file <path inside the module>
//	<<<<<<<
//	old text (must occur exactly once)
//	=======
//	new text
//	>>>>>>>
//
// Every anchor is checked: a version mismatch with go.mod or an old text
// that is missing or ambiguous fails the build, so a dependency upgrade can
// never silently ship an unpatched binary.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	outDir     = "build/modpatch"
	patchedMod = "build/go.patched.mod"
	patchedSum = "build/go.patched.sum"
)

type edit struct{ old, new string }

type filePatch struct {
	path  string
	edits []edit
}

type modulePatch struct {
	source  string
	module  string
	version string
	files   []*filePatch
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "modpatch:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		matches, err := filepath.Glob("patches/*.patch")
		if err != nil {
			return err
		}
		args = matches
	}
	var mods []*modulePatch
	for _, p := range args {
		ms, err := parsePatchFile(p)
		if err != nil {
			return err
		}
		mods = append(mods, ms...)
	}
	if err := os.RemoveAll(outDir); err != nil {
		return err
	}
	modBytes, err := os.ReadFile("go.mod")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(patchedMod), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(patchedMod, modBytes, 0o644); err != nil {
		return err
	}
	if sum, err := os.ReadFile("go.sum"); err == nil {
		if err := os.WriteFile(patchedSum, sum, 0o644); err != nil {
			return err
		}
	}
	for _, m := range mods {
		dir, err := applyModule(m)
		if err != nil {
			return fmt.Errorf("%s (%s): %w", m.module, m.source, err)
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if out, err := exec.Command("go", "mod", "edit", "-modfile="+patchedMod,
			"-replace="+m.module+"="+filepath.ToSlash(abs)).CombinedOutput(); err != nil {
			return fmt.Errorf("go mod edit: %v: %s", err, out)
		}
		fmt.Printf("modpatch: %s@%s patched (%s)\n", m.module, m.version, m.source)
	}
	return nil
}

// applyModule copies the pinned module out of the module cache and applies
// its edits, returning the patched directory.
func applyModule(m *modulePatch) (string, error) {
	var info struct {
		Path, Version, Dir string
		Replace            *struct{ Path, Version string }
	}
	out, err := exec.Command("go", "list", "-m", "-json", m.module).Output()
	if err != nil {
		return "", fmt.Errorf("go list -m: %w", err)
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return "", err
	}
	if info.Replace != nil {
		return "", fmt.Errorf("already replaced in go.mod (%s); patch the replacement instead", info.Replace.Path)
	}
	if info.Version != m.version {
		return "", fmt.Errorf("patch is pinned to %s but go.mod requires %s; re-verify the patch against the new version and update its header", m.version, info.Version)
	}
	if info.Dir == "" {
		dl, err := exec.Command("go", "mod", "download", "-json", m.module+"@"+m.version).Output()
		if err != nil {
			return "", fmt.Errorf("go mod download: %w", err)
		}
		if err := json.Unmarshal(dl, &info); err != nil {
			return "", err
		}
	}
	dst := filepath.Join(outDir, strings.ReplaceAll(m.module, "/", "_")+"@"+m.version)
	if err := copyTree(info.Dir, dst); err != nil {
		return "", err
	}
	for _, f := range m.files {
		path := filepath.Join(dst, filepath.FromSlash(f.path))
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		crlf := bytes.Contains(raw, []byte("\r\n"))
		src := strings.ReplaceAll(string(raw), "\r\n", "\n")
		for i, e := range f.edits {
			switch n := strings.Count(src, e.old); n {
			case 1:
				src = strings.Replace(src, e.old, e.new, 1)
			case 0:
				return "", fmt.Errorf("%s: edit %d: old text not found", f.path, i+1)
			default:
				return "", fmt.Errorf("%s: edit %d: old text occurs %d times", f.path, i+1, n)
			}
		}
		if crlf {
			src = strings.ReplaceAll(src, "\n", "\r\n")
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			return "", err
		}
	}
	return dst, nil
}

// copyTree copies a module directory; module-cache files are read-only, so
// copies are written with fresh, writable modes.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func parsePatchFile(path string) ([]*modulePatch, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var mods []*modulePatch
	var cur *modulePatch
	var file *filePatch
	fail := func(i int, msg string) error { return fmt.Errorf("%s:%d: %s", path, i+1, msg) }
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "=== module "):
			f := strings.Fields(strings.TrimPrefix(line, "=== module "))
			if len(f) != 2 {
				return nil, fail(i, "want `=== module <path> <version>`")
			}
			cur = &modulePatch{source: path, module: f[0], version: f[1]}
			file = nil
			mods = append(mods, cur)
		case strings.HasPrefix(line, "=== file "):
			if cur == nil {
				return nil, fail(i, "file before module")
			}
			file = &filePatch{path: strings.TrimSpace(strings.TrimPrefix(line, "=== file "))}
			cur.files = append(cur.files, file)
		case line == "<<<<<<<":
			if file == nil {
				return nil, fail(i, "edit before file")
			}
			start := i
			var old, repl []string
			target := &old
			closed := false
			for i++; i < len(lines); i++ {
				switch lines[i] {
				case "=======":
					target = &repl
					continue
				case ">>>>>>>":
					closed = true
				}
				if closed {
					break
				}
				*target = append(*target, lines[i])
			}
			if !closed || target != &repl {
				return nil, fail(start, "unterminated edit block")
			}
			e := edit{old: strings.Join(old, "\n") + "\n", new: strings.Join(repl, "\n") + "\n"}
			if strings.TrimSpace(e.old) == "" {
				return nil, fail(start, "empty old text")
			}
			file.edits = append(file.edits, e)
		case strings.TrimSpace(line) == "", strings.HasPrefix(line, "#"):
		default:
			return nil, fail(i, "unexpected line outside an edit block")
		}
	}
	for _, m := range mods {
		if len(m.files) == 0 {
			return nil, fmt.Errorf("%s: module %s has no files", path, m.module)
		}
	}
	return mods, nil
}
