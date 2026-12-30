// Package agentpresets is the Go port of @deepseek-ai/dsh-agent-presets:
// the per-session composition roster. Each preset is a directory
// holding an `agent.cordis.yml` composition file; an agent that
// "joins" a preset gets that composition installed in its scoped
// context.
//
// Phase 1 ships the minimum viable surface (docs/migration.md §11.10):
//
//   - One shipped preset ("standard") at presets/standard/
//   - Two Typert RPCs: agentPresets.list + agentPresets.read
//   - A settings namespace "agent-presets" with a Default field
//   - A Mount(actx, presetID) entry point for the AgentRegistry
//     to call during agent creation
//
// Deferred to a follow-up P1-21 phase:
//   - 3 more shipped presets (ptc, minimal, cordis)
//   - User-authored preset CRUD (copy/delete)
//   - composeFrom for child agents
//   - Plugin-inventory agentPresets block
//   - Overlays.ToolAllow/ToolDeny runtime filter
package agentpresets

import (
	"errors"
	"regexp"
)

// PresetTrust is the trust classification of a preset directory.
// dsh parity: "system" presets are read-only and bundled by the host;
// "user" presets are writable and live under ~/.agent-presets.
type PresetTrust string

const (
	TrustSystem PresetTrust = "system"
	TrustUser   PresetTrust = "user"
)

// presetIDPattern matches dsh PRESET_ID: lowercase alphanumeric +
// hyphens, must start with alphanumeric.
var presetIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidatePresetID enforces the dsh PRESET_ID shape.
func ValidatePresetID(id string) error {
	if !presetIDPattern.MatchString(id) {
		return errors.New("agent-presets: preset id must match ^[a-z0-9][a-z0-9-]*$")
	}
	return nil
}

// CompositionFile is the file name each preset directory must
// contain (dsh COMPOSITION_FILE).
const CompositionFile = "agent.cordis.yml"

// MetadataFile is the optional locale / display metadata file
// (dsh METADATA_FILE). Format: YAML with `name`, `description`,
// `order` keys.
const MetadataFile = "preset.yml"

// AgentPreset is the discovery-time record for one preset directory.
// `Path` is the absolute path to the directory; `Broken` indicates
// the directory is missing the composition file or the metadata
// failed to parse (consumers render it as disabled).
type AgentPreset struct {
	ID          string      `json:"id"`
	Trust       PresetTrust `json:"trust"`
	Path        string      `json:"path"`
	Name        string      `json:"name,omitempty"`
	Description string      `json:"description,omitempty"`
	Order       int         `json:"order,omitempty"`
	Broken      bool        `json:"broken,omitempty"`
}

// Settings is the user-overridable settings slice (dsh
// AgentPresetSettings). The settings service registers this under
// the "agent-presets" namespace; the host reads `default` to resolve
// the implicit preset for agents that don't pass one.
type Settings struct {
	Default string `json:"default,omitempty"`
}

// Config is the composition entry.
type Config struct {
	// Default is the preset id used when an agent doesn't specify one.
	// Optional; falls back to the first shipped preset.
	Default string
	// IncludeShippedRoot mounts the bundled presets/ directory.
	IncludeShippedRoot bool
	// IncludeUserRoot mounts ~/.agent-presets/.
	IncludeUserRoot bool
}

// DefaultConfig returns the dsh-parity defaults (both roots on, no
// default preset — the first shipped preset wins).
func DefaultConfig() Config {
	return Config{
		IncludeShippedRoot: true,
		IncludeUserRoot:    true,
	}
}

// SettingsNamespace is the cordis settings namespace this plugin
// registers under. dsh verbatim.
const SettingsNamespace = "agent-presets"
