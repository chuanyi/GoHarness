package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FileNode is one entry in the directory tree.
type FileNode struct {
	Name     string
	FullPath string
	IsDir    bool
	Expanded bool
	Loaded   bool // true once os.ReadDir has been called on this dir
	Children []*FileNode
	Parent   *FileNode
}

// VisibleNode is one rendered row in the flattened tree list.
type VisibleNode struct {
	Node  *FileNode
	Depth int
}

// Flatten walks the tree depth-first and returns only currently-visible rows.
// The root node itself is not included as a row.
func Flatten(root *FileNode) []VisibleNode {
	var out []VisibleNode
	var walk func(n *FileNode, depth int)
	walk = func(n *FileNode, depth int) {
		if n != root {
			out = append(out, VisibleNode{Node: n, Depth: depth})
		}
		if n.IsDir && n.Expanded {
			for _, c := range n.Children {
				walk(c, depth+1)
			}
		}
	}
	walk(root, -1)
	return out
}

// LoadChildren reads a directory from disk and populates node.Children,
// merging with any existing children to preserve expansion state.
func LoadChildren(node *FileNode) error {
	entries, err := os.ReadDir(node.FullPath)
	if err != nil {
		return err
	}

	existing := make(map[string]*FileNode, len(node.Children))
	for _, c := range node.Children {
		existing[c.Name] = c
	}

	var children []*FileNode
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if prev, ok := existing[name]; ok {
			prev.IsDir = e.IsDir()
			if prev.IsDir && prev.Expanded && prev.Loaded {
				_ = LoadChildren(prev)
			}
			children = append(children, prev)
		} else {
			child := &FileNode{
				Name:     name,
				FullPath: filepath.Join(node.FullPath, name),
				IsDir:    e.IsDir(),
				Parent:   node,
			}
			children = append(children, child)
		}
	}

	// Sort: dirs first, then alphabetically within each group.
	sort.Slice(children, func(i, j int) bool {
		ci, cj := children[i], children[j]
		if ci.IsDir != cj.IsDir {
			return ci.IsDir
		}
		return strings.ToLower(ci.Name) < strings.ToLower(cj.Name)
	})

	node.Children = children
	node.Loaded = true
	return nil
}

// RefreshAll recursively refreshes all currently-expanded directories.
func RefreshAll(node *FileNode) {
	if !node.IsDir || !node.Expanded {
		return
	}
	_ = LoadChildren(node)
	for _, c := range node.Children {
		RefreshAll(c)
	}
}

// ReadFilePreview reads a file and returns it wrapped for the <markdown> renderer.
// Code files are fenced with their language, .md files are returned as-is.
// Binary files and read errors return a descriptive message.
func ReadFilePreview(path string) (string, error) {
	const maxBytes = 64 * 1024
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	// Detect binary by scanning for null bytes in the first 512 bytes.
	checkLen := len(data)
	if checkLen > 512 {
		checkLen = 512
	}
	for _, b := range data[:checkLen] {
		if b == 0 {
			return fmt.Sprintf("*(binary file: %s)*", filepath.Base(path)), nil
		}
	}

	if len(data) > maxBytes {
		data = append(data[:maxBytes], []byte("\n\n*(truncated at 64 KB)*")...)
	}

	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	content := strings.ReplaceAll(string(data), "\t", "    ")
	if ext == "md" || ext == "markdown" {
		return content, nil
	}

	lang := extToLang(ext)
	return fmt.Sprintf("```%s\n%s\n```", lang, content), nil
}

func extToLang(ext string) string {
	switch ext {
	case "go":
		return "go"
	case "ts", "tsx":
		return "typescript"
	case "js", "jsx":
		return "javascript"
	case "json":
		return "json"
	case "sh", "bash":
		return "bash"
	case "py":
		return "python"
	case "rs":
		return "rust"
	case "yaml", "yml":
		return "yaml"
	case "toml":
		return "toml"
	case "sql":
		return "sql"
	case "html":
		return "html"
	case "css":
		return "css"
	case "c", "h":
		return "c"
	case "cpp", "cc", "cxx", "hpp":
		return "cpp"
	case "java":
		return "java"
	default:
		return ext
	}
}
