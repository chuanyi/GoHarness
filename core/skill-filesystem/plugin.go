// Package skillfilesystem is the Go port of
// @deepseek-ai/dsh-skill-filesystem (extended subset): one or more
// LocalProvider instances, each rooted at a skill directory; the
// plugin enumerates the project-dsh, project-agents, and harness-home
// roots and registers a separate provider for each so a per-source
// Snapshot view is available.
//
// Design notes (vs dsh):
//   - YAML frontmatter is now parsed (was stripped-and-ignored in the
//     initial port). Fields: `description`, `disable-model-invocation`
//     (negated → ModelInvocable), `user-invocable`. Invalid YAML
//     falls back to file-derived defaults (the file still loads; the
//     bad frontmatter is dropped, not fatal).
//   - single-paragraph files: the first paragraph becomes both the
//     description (truncated to 240 chars) AND the body, so a
//     `skills.get` on a single-line skill still returns the full
//     text. (Earlier port returned content: "\n" for these.)
//   - Multiple roots: project-dsh > project-agents > user-dsh. Each
//     root is its own LocalProvider with its own providerName
//     ("project-dsh" / "project-agents" / "user-dsh"); last-registered
//     wins on duplicates, so user-dsh is registered first and
//     project-dsh last (dsh mirror).
//   - fsnotify watcher (S2-2.5): per-root, 200ms debounced, fires
//     `skill.Registry.Reload()` which rebuilds the merged catalog and
//     emits `skills/change`. Survives until the cordis fiber disposes
//     (Stop func closes the watcher).

package skillfilesystem

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"gocordis/cordis"
	"gocordis/loader"
	"gopkg.in/yaml.v3"

	"go-harness/core/skill"
)

// PluginName is the cordis plugin name.
const PluginName = "skill-filesystem"

// DefaultSkillDir is the harness-home skills directory (dsh
// `<DSH_HOME>/skills`).
const DefaultSkillDir = "skills"

// ProjectDSHDir is the project-local skills root (dsh
// `<cwd>/.dsh/skills`).
const ProjectDSHDir = ".dsh/skills"

// ProjectAgentsDir is the project-agents skills root (dsh
// `<cwd>/.agents/skills`).
const ProjectAgentsDir = ".agents/skills"

// homeProvider is the boot "home" service shape.
type homeProvider interface {
	DirPath() string
}

// cwdProvider is the optional cwd service (some installations provide
// a context-bound cwd that differs from os.Getwd).
type cwdProvider interface {
	Dir() string
}

// LocalProvider contributes one disk-backed catalog.
type LocalProvider struct {
	name string
	root string
	rank int
}

// NewLocalProvider builds a provider over an explicit root with the
// default rank (0 — eclipsed by any project root). Empty root
// disables discovery (returns an empty catalog).
func NewLocalProvider(name, root string) *LocalProvider {
	return &LocalProvider{name: name, root: root}
}

// NewRankedProvider builds a LocalProvider with an explicit rank.
// Use it from composition code (e.g. skill-filesystem.Plugin.Apply)
// to express root priority: project-dsh=20, project-agents=10,
// user-dsh=0.
func NewRankedProvider(name, root string, rank int) *LocalProvider {
	return &LocalProvider{name: name, root: root, rank: rank}
}

// ProjectProviders returns the skill roots for this working directory,
// in catalog order.
func ProjectProviders(cwd string) []*LocalProvider {
	if cwd == "" {
		return nil
	}
	return []*LocalProvider{
		NewLocalProvider("project-dsh", filepath.Join(cwd, ProjectDSHDir)),
		NewLocalProvider("project-agents", filepath.Join(cwd, ProjectAgentsDir)),
	}
}

// SessionCatalog resolves the session roots on each request. Overlay in
// reverse priority order so .dsh wins over .agents, then shared skills.
// Apply invocation policy only after resolution; never fall through a denial.
func SessionCatalog(reg *skill.Registry, cwd string) skill.Catalog {
	catalog := reg.Shared()
	// Relative paths would implicitly use the server process working directory.
	if !filepath.IsAbs(cwd) {
		return catalog
	}
	roots := ProjectProviders(cwd)
	for i := len(roots) - 1; i >= 0; i-- {
		for _, def := range roots[i].List() {
			catalog[def.Name] = def
		}
	}
	return catalog
}

// ProviderName returns the catalog's provider label.
func (p *LocalProvider) ProviderName() string { return p.name }

// Rank returns the priority used to break ties when multiple
// providers expose the same skill name. Higher rank wins (dsh parity).
func (p *LocalProvider) Rank() int { return p.rank }

// List scans the root for skill files OR skill folders (dsh parity):
//
//   - Single-file: `<root>/<name>.md` produces a skill whose
//     ResourceBase is the absolute path of `<root>`. Auxiliary files
//     placed alongside the .md (e.g. `<root>/scripts/`) are reachable
//     via ResourceBase + a relative path.
//
//   - Folder: `<root>/<name>/SKILL.md` produces a skill whose
//     ResourceBase is the absolute path of `<root>/<name>`. Auxiliary
//     files placed inside the folder (scripts/, configs/, references/)
//     are reachable via ResourceBase + a relative path.
//
// A single name cannot be both a .md file and a folder at the same
// time (the iteration order is undefined; the last seen wins).
func (p *LocalProvider) List() []skill.Definition {
	if p.root == "" {
		return nil
	}
	absRoot, err := filepath.Abs(p.root)
	if err != nil {
		absRoot = p.root
	}
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return nil
	}
	out := make([]skill.Definition, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		// Folder-style skill: <name>/SKILL.md
		if e.IsDir() {
			if !isSkillName(name) {
				continue
			}
			skillMD := filepath.Join(p.root, name, "SKILL.md")
			body, err := os.ReadFile(skillMD)
			if err != nil {
				continue
			}
			absDir, err := filepath.Abs(filepath.Join(p.root, name))
			if err != nil {
				absDir = filepath.Join(p.root, name)
			}
			def := parseFile(name, p.name, skillMD, string(body))
			def.ResourceBase = absDir
			out = append(out, def)
			continue
		}
		// Single-file skill: <name>.md
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		base := strings.TrimSuffix(name, ".md")
		if !isSkillName(base) {
			continue
		}
		fullPath := filepath.Join(p.root, name)
		body, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		def := parseFile(base, p.name, fullPath, string(body))
		// Single-file skill: resourceBase is the containing root so
		// the model can reach sibling directories like scripts/.
		def.ResourceBase = absRoot
		out = append(out, def)
	}
	return out
}

// frontmatter is the YAML shape between the leading `---` fences.
// Pointer-typed invocation fields let us distinguish "not specified"
// (default) from an explicit `false` (which must also be honored).
type frontmatter struct {
	Description            string `yaml:"description"`
	DisableModelInvocation *bool  `yaml:"disable-model-invocation"`
	UserInvocable          *bool  `yaml:"user-invocable"`
}

// parseFile decodes one .md file into a Definition: frontmatter
// (parsed + applied to the invocation policy), description (frontmatter
// override or first-paragraph fallback), and body (full content with
// the frontmatter fence stripped, including for single-paragraph
// files where the body == the paragraph).
func parseFile(base, providerLabel, path, raw string) skill.Definition {
	fm, body := splitFrontmatter(raw)
	desc, content := splitFirstParagraph(body)

	inv := skill.InvocationPolicy{
		ModelInvocable: true,
		UserInvocable:  true,
	}
	if fm.DisableModelInvocation != nil {
		inv.ModelInvocable = !*fm.DisableModelInvocation
	}
	if fm.UserInvocable != nil {
		inv.UserInvocable = *fm.UserInvocable
	}
	if fm.Description != "" {
		desc = fm.Description
	}
	// Apply the catalog cap last so a frontmatter override does not
	// bypass the truncation that splitFirstParagraph normally applies.
	if len(desc) > 240 {
		desc = desc[:237] + "..."
	}
	return skill.Definition{
		Summary: skill.Summary{
			Name:        base,
			Description: desc,
			Invocation:  inv,
			Source:      providerLabel,
			Provider:    providerLabel,
			Path:        path,
		},
		Content: content,
	}
}

// splitFrontmatter returns the parsed frontmatter (or zero-value on
// absent / invalid YAML) and the body with the leading `---\n…\n---\n`
// fence stripped. Invalid YAML is non-fatal: the file still loads with
// the file-derived defaults.
func splitFrontmatter(body string) (frontmatter, string) {
	if !strings.HasPrefix(body, "---") {
		return frontmatter{}, body
	}
	lines := strings.Split(body, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return frontmatter{}, body
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			yamlText := strings.Join(lines[1:i], "\n")
			tail := strings.Join(lines[i+1:], "\n")
			var fm frontmatter
			// Invalid YAML → zero-value frontmatter. The file is
			// otherwise valid; do not refuse to load it.
			_ = yaml.Unmarshal([]byte(yamlText), &fm)
			return fm, tail
		}
	}
	// Fence never closed — treat the whole file as body.
	return frontmatter{}, body
}

// splitFirstParagraph peels the first non-empty paragraph (up to a
// blank line) as the description (truncated to 240 chars); the rest
// is the body. For a single-paragraph file the body collapses to the
// whole paragraph (trimmed) so a `skills.get` still returns the full
// text — the S2-0 baseline caught this as a real bug.
func splitFirstParagraph(body string) (string, string) {
	lines := strings.Split(body, "\n")
	// Skip leading blank lines.
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	// Collect the first paragraph.
	first := []string{}
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			break
		}
		first = append(first, line)
		i++
	}
	var desc string
	if len(first) > 0 {
		desc = strings.Join(first, " ")
	}
	if len(desc) > 240 {
		desc = desc[:237] + "..."
	}
	// Body: everything after the consumed paragraph (including the
	// blank line that terminated it).
	rest := strings.TrimLeft(strings.Join(lines[i:], "\n"), "\n")
	if rest == "" {
		// Single-paragraph file (S2-0 fix): body falls back to the
		// whole paragraph so skills.get still returns the full text.
		rest = strings.TrimSpace(body)
		if rest == "" {
			rest = "\n"
		}
	}
	return desc, rest
}

// isSkillName enforces the dsh kebab-case grammar (`^[a-z0-9]+(?:-[a-z0-9]+)*$`):
// first char must be a letter or digit (no leading dash), every other
// char must be a letter, digit, or non-leading dash, no trailing dash.
// Kept private to this package; future skill-seam packages may expose
// it as a public helper when the schema normalizes.
func isSkillName(name string) bool {
	if name == "" {
		return false
	}
	first := name[0]
	if first < 'a' || first > 'z' {
		if first < '0' || first > '9' {
			return false
		}
	}
	prevDash := false
	for _, r := range name {
		if r >= 'a' && r <= 'z' {
			prevDash = false
			continue
		}
		if r >= '0' && r <= '9' {
			prevDash = false
			continue
		}
		if r == '-' && !prevDash {
			prevDash = true
			continue
		}
		return false
	}
	if prevDash {
		return false // no trailing dash
	}
	return true
}

func init() { loader.Register(PluginName, Plugin()) }

// watchDebounce is the per-root debounce window. fsnotify emits a
// burst on every save; coalescing into one Reload keeps the
// skills/change firehose quiet.
const watchDebounce = 200 * time.Millisecond

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Inject: []string{
			"home",
			"skills",
		},
		Apply: func(ctx *cordis.Context, _ any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("%s: home service missing", PluginName)
			}
			reg, ok := cordis.GetAs[*skill.Registry](ctx, skill.ServiceName)
			if !ok {
				return fmt.Errorf("%s: skills service missing", PluginName)
			}
			cwd := resolveCwd(ctx)

			// Register with explicit rank so dsh's priority chain
			// (project-dsh > project-agents > user-dsh) survives even
			// when the project roots are mounted before the user
			// root. Within the same rank, last-registered-wins
			// (LIFO) still applies. Each root is its own provider so
			// the Snapshot per-provider view is honest.
			roots := []struct {
				label, path string
				rank        int
			}{
				{"user-dsh", filepath.Join(home.DirPath(), DefaultSkillDir), 0},
			}
			if cwd != "" {
				roots = append(roots,
					struct {
						label, path string
						rank        int
					}{"project-agents", filepath.Join(cwd, ProjectAgentsDir), 10},
					struct {
						label, path string
						rank        int
					}{"project-dsh", filepath.Join(cwd, ProjectDSHDir), 20},
				)
			}

			for _, root := range roots {
				if root.path == "" {
					continue
				}
				if _, err := os.Stat(root.path); err != nil {
					continue
				}
				reg.Register(NewRankedProvider(root.label, root.path, root.rank))
				// Per-root watcher (S2-2.5): a failure here is logged
				// but does NOT fail plugin activation — the registry
				// still works at startup, it just won't auto-refresh
				// when files change.
				if err := watchRoot(ctx, reg, root.label, root.path); err != nil {
					ctx.Logger().Warn("skill-filesystem: watch failed",
						"label", root.label, "root", root.path, "err", err)
				}
			}
			return nil
		},
	}
}

// watchRoot attaches an fsnotify watcher to root and runs a goroutine
// that, after `watchDebounce` of quiet, calls reg.Reload() so the
// merged catalog reflects the latest disk state. The watcher closes
// when the cordis fiber disposes (ctx.Effect disposer).
func watchRoot(ctx *cordis.Context, reg *skill.Registry, label, root string) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("new watcher: %w", err)
	}
	if err := w.Add(root); err != nil {
		_ = w.Close()
		return fmt.Errorf("watch %s: %w", root, err)
	}
	stop := make(chan struct{})
	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				// Ignore non-.md noise (e.g. atomic-write temp files).
				if !strings.HasSuffix(ev.Name, ".md") {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(watchDebounce)
					timerC = timer.C
				} else {
					timer.Reset(watchDebounce)
				}
			case <-timerC:
				reg.Reload()
				timer = nil
				timerC = nil
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			close(stop)
			_ = w.Close()
			return nil
		}, nil
	})
}

// WatchRootForTest exposes watchRoot for external tests. The label
// argument is for log readability only; production callers go through
// Plugin.Apply.
func WatchRootForTest(ctx *cordis.Context, reg *skill.Registry, label, root string) error {
	return watchRoot(ctx, reg, label, root)
}

// resolveCwd returns the process cwd, falling back to the optional
// cordis cwd service if the home fiber exposes one.
func resolveCwd(ctx *cordis.Context) string {
	if c, ok := cordis.GetAs[cwdProvider](ctx, "cwd"); ok && c != nil {
		return c.Dir()
	}
	d, err := os.Getwd()
	if err != nil {
		return ""
	}
	return d
}
