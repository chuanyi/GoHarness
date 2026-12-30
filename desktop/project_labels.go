package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Use the same path groups as navigation, including unregistered history.
// Filtering, paging and folding must not change a project's label.
func (a *desktop) projectHint(path string) string {
	includeHidden := a.archived || a.pendingOnly
	if a.projectHints == nil || a.hintsIncludeHidden != includeHidden {
		a.hintsIncludeHidden = includeHidden
		a.projectHints = make(map[string]string)
		byName := make(map[string][]string)
		for _, g := range a.projectGroups() {
			w := g.project
			if w.Path == "" || (a.projectPrefs[pathKey(w.Path)].Hidden && !includeHidden && !samePath(w.Path, a.focusPath)) {
				continue
			}
			name := w.Title
			if name == "" {
				name = labelPath(w.Path)
			}
			key := strings.ToLower(name)
			byName[key] = append(byName[key], w.Path)
		}
		for _, paths := range byName {
			if len(paths) > 1 {
				distinguishProjects(paths, a.projectHints)
			}
		}
	}
	return a.projectHints[pathKey(path)]
}

func (a *desktop) projectLabel(path string) string {
	title := a.projectTitle(path)
	if hint := a.projectHint(path); hint != "" {
		return title + " · " + hint
	}
	return title
}

func (a *desktop) newChatLabel(path string) string {
	if path == "" {
		return tr("打开项目文件夹")
	}
	return fmt.Sprintf(tr("在 %s 中新建会话"), a.projectLabel(path))
}

// Compare shortest directory suffixes across the whole group. Siblings with
// identical custom titles need the actual directory name instead of the parent.
func distinguishProjects(paths []string, hints map[string]string) {
	parents := make(map[string]int)
	for _, p := range paths {
		parents[pathKey(filepath.Dir(p))]++
	}
	sources := make([]string, len(paths))
	for i, p := range paths {
		dir := filepath.Dir(p)
		if parents[pathKey(dir)] > 1 {
			dir = p
		}
		sources[i] = dir
	}
	// A sibling's own path can also be another project's parent. In that
	// case use actual paths throughout, so even nested aliases remain unique.
	seen := make(map[string]bool)
	for _, dir := range sources {
		if seen[pathKey(dir)] {
			sources = paths
			break
		}
		seen[pathKey(dir)] = true
	}
	counts := make(map[string]int)
	parts := make([][]string, len(paths))
	for i, dir := range sources {
		clean := filepath.ToSlash(filepath.Clean(dir))
		parts[i] = strings.Split(clean, "/")
		if filepath.Dir(dir) == dir {
			parts[i] = []string{clean}
		}
		for j := range parts[i] {
			counts[pathKey(strings.Join(parts[i][j:], "/"))]++
		}
	}
	for i, p := range paths {
		for j := len(parts[i]) - 1; j >= 0; j-- {
			suffix := strings.Join(parts[i][j:], "/")
			if suffix != "" && (j == 0 || counts[pathKey(suffix)] == 1) {
				hints[pathKey(p)] = suffix
				break
			}
		}
	}
}
