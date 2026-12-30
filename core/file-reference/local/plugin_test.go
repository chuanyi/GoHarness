package filereferencelocal

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	filereference "go-harness/core/file-reference"
)

func writeTree(t *testing.T, root string, entries map[string]string) {
	t.Helper()
	for rel, body := range entries {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func TestLocalService_List_PrefixAndSubstring(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"src/main.go":        "package main",
		"src/util/helper.go": "package util",
		"docs/readme.md":     "hi",
		"scripts/build.sh":   "echo",
	})

	svc := &LocalService{}
	ctx := context.Background()

	prefixHits, err := svc.List(ctx, filereference.AgentCtx{Cwd: root}, "src/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(prefixHits) == 0 {
		t.Fatalf("expected prefix hits, got 0")
	}
	for _, h := range prefixHits {
		if h.Kind != filereference.KindFile && h.Kind != filereference.KindDirectory {
			t.Errorf("unexpected kind: %q", h.Kind)
		}
		if filepath.Base(h.Path) == "" {
			t.Errorf("empty basename: %q", h.Path)
		}
	}

	subHits, err := svc.List(ctx, filereference.AgentCtx{Cwd: root}, "main")
	if err != nil {
		t.Fatalf("List substring: %v", err)
	}
	foundMain := false
	for _, h := range subHits {
		if filepath.Base(h.Path) == "main.go" {
			foundMain = true
		}
	}
	if !foundMain {
		t.Errorf("expected substring hit on main.go, got %+v", subHits)
	}
}

func TestLocalService_List_EmptyQueryReturnsTopN(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"a.go":           "1",
		"b.go":           "2",
		"dirA/c.go":      "3",
		"dirB/dirC/d.go": "4",
	})

	svc := &LocalService{}
	ctx := context.Background()
	hits, err := svc.List(ctx, filereference.AgentCtx{Cwd: root}, "")
	if err != nil {
		t.Fatalf("List empty: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected top-N hits for empty query")
	}
}

func TestLocalService_List_ExcludesDefaultNames(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"keep.go":                   "1",
		"node_modules/dep/index.js": "ignored",
		".git/HEAD":                 "ignored",
		"dist/bundle.js":            "ignored",
	})

	svc := &LocalService{}
	ctx := context.Background()
	hits, err := svc.List(ctx, filereference.AgentCtx{Cwd: root}, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, h := range hits {
		if containsSegment(h.Path, "node_modules") ||
			containsSegment(h.Path, ".git") ||
			containsSegment(h.Path, "dist") {
			t.Errorf("excluded dir leaked: %q", h.Path)
		}
	}
}

func TestLocalService_List_NoCwdEmpty(t *testing.T) {
	svc := &LocalService{}
	ctx := context.Background()
	hits, err := svc.List(ctx, filereference.AgentCtx{Cwd: ""}, "x")
	if err != nil {
		t.Fatalf("List empty cwd: %v", err)
	}
	if len(hits) != 0 {
		t.Errorf("expected empty, got %+v", hits)
	}
}

func TestLocalService_List_RelativeCwdEmpty(t *testing.T) {
	svc := &LocalService{}
	ctx := context.Background()
	hits, err := svc.List(ctx, filereference.AgentCtx{Cwd: "relative/path"}, "x")
	if err != nil {
		t.Fatalf("List relative cwd: %v", err)
	}
	if len(hits) != 0 {
		t.Errorf("expected empty for relative cwd, got %+v", hits)
	}
}

func TestLocalService_List_DirectoryHasTrailingSlash(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"docs/intro.md": "hi",
	})

	svc := &LocalService{}
	ctx := context.Background()
	hits, err := svc.List(ctx, filereference.AgentCtx{Cwd: root}, "docs")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	foundDir := false
	for _, h := range hits {
		if h.Kind == filereference.KindDirectory && h.Path == "docs/" {
			foundDir = true
		}
	}
	if !foundDir {
		t.Errorf("expected directory hit with trailing slash, got %+v", hits)
	}
}

// containsSegment returns true if `seg` appears as a slash-separated
// path segment in `p`. Cross-platform: uses filepath.ToSlash so the
// behavior is identical on Windows and Unix.
func containsSegment(p, seg string) bool {
	slash := filepath.ToSlash(p)
	for i := 0; i < len(slash); {
		j := i
		for j < len(slash) && slash[j] != '/' {
			j++
		}
		if slash[i:j] == seg {
			return true
		}
		i = j + 1
	}
	return false
}
