package agentpresets

import (
	"fmt"
	"os"
	"path/filepath"

	"gocordis/cordis"
	"gocordis/loader"

	"gopkg.in/yaml.v3"
)

// compositionRow is one entry in agent.cordis.yml. Phase 1 reads the
// minimum shape: `{ id, config? }`. Groups (`groups:` + nested entries)
// are flattened to their children; dsh's full Cordis Include tree
// lands in a follow-up phase.
type compositionRow struct {
	ID     string                 `yaml:"id"`
	Name   string                 `yaml:"name"`
	Config map[string]any         `yaml:"config"`
	Groups []compositionGroupDecl `yaml:"groups"`
}

type compositionGroupDecl struct {
	ID      string           `yaml:"id"`
	Entries []compositionRow `yaml:"entries"`
}

// mountComposition parses one preset's agent.cordis.yml and installs
// each entry into actx. Phase 1: each entry is invoked as a plugin
// via cordis.Plugin(entry.ID, entry.Config). A failure returns the
// first install error; the caller (AgentRegistry) rolls the agent
// back via Dispose on actx.
func mountComposition(actx *cordis.Context, presetDir string) error {
	full := filepath.Join(presetDir, CompositionFile)
	bs, err := os.ReadFile(full)
	if err != nil {
		return fmt.Errorf("agent-presets: read %s: %w", full, err)
	}
	// The file may be a top-level list or a {entries: [...]} object.
	var top compositionDoc
	if err := yaml.Unmarshal(bs, &top); err != nil {
		return fmt.Errorf("agent-presets: parse %s: %w", full, err)
	}
	rows := top.Entries
	if len(rows) == 0 && len(top.Groups) > 0 {
		// Some compositions nest under a top-level "groups:" key.
		rows = flattenGroups(top.Groups)
	}
	for _, r := range rows {
		if err := installOne(actx, r); err != nil {
			return fmt.Errorf("agent-presets: install %s: %w", r.ID, err)
		}
	}
	return nil
}

// compositionDoc supports both shapes dsh produces:
//   - top-level list under `entries:` (most presets)
//   - nested `groups:` blocks (dsh legacy)
type compositionDoc struct {
	Entries []compositionRow       `yaml:"entries"`
	Groups  []compositionGroupDecl `yaml:"groups"`
}

func flattenGroups(groups []compositionGroupDecl) []compositionRow {
	var out []compositionRow
	for _, g := range groups {
		out = append(out, g.Entries...)
	}
	return out
}

// installOne resolves the plugin via the compile-time loader
// registry (each plugin package calls loader.Register from init())
// and mounts it onto actx. cordis returns a Fiber; we surface the
// first Apply error.
//
// dsh parallel: dsh goes through the loader's Include tree; we use
// the simpler flat-loop path since Phase 1 ships no nested groups.
func installOne(actx *cordis.Context, row compositionRow) error {
	name := row.ID
	if row.Name != "" {
		name = row.Name
	}
	p, ok := loader.Resolve(name)
	if !ok {
		return fmt.Errorf("agent-presets: unknown plugin %q (not in compile-time registry — check boot/register.go)", name)
	}
	fiber, err := actx.Plugin(p, row.Config)
	if err != nil {
		return err
	}
	if fiber == nil {
		return fmt.Errorf("agent-presets: plugin %q returned nil fiber", name)
	}
	if fiber.Err() != nil {
		return fmt.Errorf("agent-presets: plugin %q failed: %w", name, fiber.Err())
	}
	return nil
}
