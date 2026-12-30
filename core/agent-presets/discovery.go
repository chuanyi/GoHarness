package agentpresets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"
)

// PresetRoot is one directory the discovery walker scans. dsh
// PresetRoot { path, trust }.
type PresetRoot struct {
	Path  string
	Trust PresetTrust
}

// discover scans the supplied roots and returns every preset entry
// found (one per subdirectory). Phase 1 ships only the system root;
// user-root support lands in a later phase.
//
// A "broken" preset (directory exists but missing agent.cordis.yml
// or unreadable preset.yml) is returned with Broken=true; the caller
// renders it as disabled in the UI.
func discover(roots []PresetRoot) ([]AgentPreset, error) {
	var out []AgentPreset
	seen := map[string]bool{}
	for _, root := range roots {
		entries, err := scanRoot(root)
		if err != nil {
			// A missing root is not an error (the root may not exist
			// on first boot); just skip it.
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			key := string(e.Trust) + ":" + e.ID
			if seen[key] {
				// dsh: user root overrides system root on collision.
				if e.Trust == TrustSystem {
					continue
				}
				// Replace the prior entry.
				out = replace(out, e)
				continue
			}
			seen[key] = true
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func replace(list []AgentPreset, p AgentPreset) []AgentPreset {
	for i := range list {
		if list[i].Trust == p.Trust && list[i].ID == p.ID {
			list[i] = p
			return list
		}
	}
	return append(list, p)
}

// scanRoot walks one root directory and returns every subdirectory
// that contains `agent.cordis.yml` as a preset entry.
func scanRoot(root PresetRoot) ([]AgentPreset, error) {
	dirs, err := os.ReadDir(root.Path)
	if err != nil {
		return nil, err
	}
	var out []AgentPreset
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(root.Path, d.Name())
		if err := ValidatePresetID(d.Name()); err != nil {
			// dsh: invalid id → broken entry.
			out = append(out, AgentPreset{
				ID:     d.Name(),
				Trust:  root.Trust,
				Path:   dir,
				Broken: true,
			})
			continue
		}
		compPath := filepath.Join(dir, CompositionFile)
		if _, err := os.Stat(compPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// No composition file → skip silently (matches dsh
				// scanRoot filter: directories without agent.cordis.yml
				// are not presets).
				continue
			}
			out = append(out, broken(d.Name(), root.Trust, dir))
			continue
		}
		entry := AgentPreset{
			ID:    d.Name(),
			Trust: root.Trust,
			Path:  dir,
		}
		meta, err := readMetadata(filepath.Join(dir, MetadataFile))
		if err != nil {
			// dsh: metadata failure → broken (composition is still
			// usable; the UI shows it with a warning).
			entry.Broken = true
		} else {
			entry.Name = meta.Name
			entry.Description = meta.Description
			entry.Order = meta.Order
		}
		out = append(out, entry)
	}
	return out, nil
}

func broken(id string, trust PresetTrust, path string) AgentPreset {
	return AgentPreset{ID: id, Trust: trust, Path: path, Broken: true}
}

// metadata is the YAML shape in preset.yml.
type metadata struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Order       int    `yaml:"order"`
}

// readMetadata parses preset.yml. A missing file returns zero
// metadata (no error); a malformed file returns an error so the
// caller marks the preset broken.
func readMetadata(path string) (metadata, error) {
	bs, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return metadata{}, nil
		}
		return metadata{}, fmt.Errorf("read %s: %w", path, err)
	}
	var m metadata
	if err := yaml.Unmarshal(bs, &m); err != nil {
		return metadata{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, nil
}

// readComposition returns the contents of the composition file for
// one preset directory. Used by the read RPC.
func readComposition(path string) (string, error) {
	full := filepath.Join(path, CompositionFile)
	bs, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	return string(bs), nil
}

// shippedPresetRoot returns the path to the bundled presets
// directory. The function searches upward from the supplied anchor
// (the process CWD for dev runs, the binary's parent dir for
// installed runs) until it finds a directory that contains
// `presets/standard/agent.cordis.yml`.
//
// This two-anchor strategy keeps the plugin portable across:
//   - `go run ./cmd/go-harness` (CWD = repo root)
//   - `go test ./core/agent-presets` (CWD = package dir)
//   - installed binary (CWD = anything)
//
// Phase 1 uses filesystem resolution; a future phase will switch to
// `//go:embed presets/` so the binary is hermetic.
func shippedPresetRoot(workingDir string) string {
	candidate := workingDir
	for i := 0; i < 8; i++ {
		probe := filepath.Join(candidate, "core", "agent-presets", "presets", "standard", CompositionFile)
		if _, err := os.Stat(probe); err == nil {
			return filepath.Join(candidate, "core", "agent-presets", "presets")
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			break
		}
		candidate = parent
	}
	// Fallback: return the dev-mode path. Plugin Apply may then fail
	// discovery cleanly, which is the right behavior when the repo
	// tree is missing.
	return filepath.Join(workingDir, "core", "agent-presets", "presets")
}

// filterByID returns the preset with the given id or ErrNotFound.
// (ErrNotFound is exported via the read RPC for the not-found wire
// code.)
var ErrNotFound = errors.New("agent-presets: preset not found")
var ErrInvalid = errors.New("agent-presets: preset invalid")

func findByID(list []AgentPreset, id string) (AgentPreset, error) {
	for _, p := range list {
		if p.ID == id {
			return p, nil
		}
	}
	return AgentPreset{}, ErrNotFound
}
