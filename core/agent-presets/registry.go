package agentpresets

import (
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// Service is the cordis service registered under ServiceName. It owns
// the resolved roster, the settings slice, and the per-preset mount
// lifecycle. Phase 1 ships the minimum: discovery + read + Mount.
//
// Phase 2 wires: user-authored preset CRUD (copy / delete), the
// plugin-inventory `agentPresets` block, subagent `composeFrom`.
//
// dsh parity: the Service is what `ctx.agentPresets` resolves to; the
// front-end's `agentPresets/list` and `agentPresets/read` Typert
// methods dispatch through this struct.
type Service struct {
	ctx     *cordis.Context
	mu      sync.RWMutex
	cfg     Config
	presets []AgentPreset
	// mounted tracks per-preset standing-mount lifecycle. Phase 1
	// treats Mount as a per-call operation (one-shot mount per agent
	// creation) rather than the dsh standing-mount optimization.
	mounted map[string]bool
	// settingsScope is the live settings snapshot for the agent-presets
	// namespace; nil when no settings service is mounted. Read by
	// CurrentDefault / ModeSelectionEnabled helpers.
	settingsScope *settings.Scope
}

// ServiceName is the cordis service key (dsh ctx.agentPresets).
const ServiceName = "agentPresets"

// newService builds the registry. callers (plugin.apply + tests)
// provide the resolved roster + ctx; the service does no further IO.
func newService(ctx *cordis.Context, cfg Config, presets []AgentPreset) *Service {
	return &Service{
		ctx:     ctx,
		cfg:     cfg,
		presets: presets,
		mounted: map[string]bool{},
	}
}

// List returns the current roster (dsh AgentPresets.list).
func (s *Service) List() []AgentPreset {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AgentPreset, len(s.presets))
	copy(out, s.presets)
	return out
}

// Default returns the configured default preset id (resolving to the
// first shipped preset when Default is empty). This is the deployment
// baseline (cordis.yml config.Default); the user-policy-aware effective
// default that the agentPresets.list handler and agent creation resolve
// through is CurrentDefault (dsh AgentPresets.defaultId via
// selectionPolicy()).
func (s *Service) Default() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defaultLocked()
}

// CurrentDefault returns the policy-effective default preset id (dsh
// AgentPresets.defaultId). When the user has enabled mode selection and
// the settings service is mounted with a non-empty user override, that
// value wins; otherwise the deployment baseline (Default) is returned.
//
// The handler reads this once per agentPresets.list call so a settings
// hot-reload between the policy read and the default read cannot leave
// the response pointing at a stale preset (dsh safe-default boundary:
// hiding the picker is also the boundary — a stale user choice from an
// older build must not silently compose a non-standard new session
// while there is no control that reports that choice).
func (s *Service) CurrentDefault() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentDefaultLocked()
}

// ModeSelectionEnabled reports whether visible preset selection is
// enabled (dsh selectionPolicy().enabled). The agentPresets.list
// handler emits this on AgentPresetRoster so the FE seat-store can hide
// the picker when the user has chosen to. Returns true when no
// settings service is mounted — without one the user has no way to
// hide the picker, so defaulting to "visible" is the safe behavior.
func (s *Service) ModeSelectionEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.modeSelectionEnabledLocked()
}

func (s *Service) defaultLocked() string {
	if s.cfg.Default != "" {
		return s.cfg.Default
	}
	for _, p := range s.presets {
		if p.Trust == TrustSystem && !p.Broken {
			return p.ID
		}
	}
	return ""
}

func (s *Service) currentDefaultLocked() string {
	if s.settingsScope == nil {
		return s.defaultLocked()
	}
	snap := s.settingsScope.Get()
	if snap == nil {
		return s.defaultLocked()
	}
	enabled, _ := snap["modeSelectionEnabled"].(bool)
	if !enabled {
		return s.defaultLocked()
	}
	if user, ok := snap["default"].(string); ok && user != "" {
		return user
	}
	return s.defaultLocked()
}

func (s *Service) modeSelectionEnabledLocked() bool {
	if s.settingsScope == nil {
		return true
	}
	snap := s.settingsScope.Get()
	if snap == nil {
		return true
	}
	enabled, _ := snap["modeSelectionEnabled"].(bool)
	return enabled
}

// Get returns one preset by id.
func (s *Service) Get(id string) (AgentPreset, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return findByID(s.presets, id)
}

// ReadDocument returns the dsh AgentPresetDocument — the composition
// text + metadata + trust. Used by the read RPC.
type ReadDocument struct {
	AgentPreset AgentPreset `json:"agentPreset"`
	Trust       PresetTrust `json:"trust"`
	Content     string      `json:"content"`
	Name        string      `json:"name,omitempty"`
	Description string      `json:"description,omitempty"`
}

// Read implements the `agentPresets.read` Typert RPC. The caller
// passes a `{ agentPreset: <string> }` payload (dsh parity — the JS
// bridge reads the flat preset id, not a nested identity record).
func (s *Service) Read(id string) (ReadDocument, error) {
	p, err := s.Get(id)
	if err != nil {
		return ReadDocument{}, err
	}
	if p.Broken {
		return ReadDocument{}, ErrInvalid
	}
	content, err := readComposition(p.Path)
	if err != nil {
		return ReadDocument{}, ErrInvalid
	}
	return ReadDocument{
		AgentPreset: p,
		Trust:       p.Trust,
		Content:     content,
		Name:        p.Name,
		Description: p.Description,
	}, nil
}

// Mount installs the preset's composition rows into the given agent
// context. Phase 1 implementation: read the composition file,
// parse it as a flat list of cordis plugin entries, install each row
// into actx via cordis.Plugin dispatch. dsh's standing-mount
// optimization is not replicated (agents are short-lived; the
// per-call cost is acceptable).
//
// The mount succeeds when the agent context can resolve every
// referenced plugin. A failure returns an error and the AgentRegistry
// rolls the agent back (the dsh invariant).
//
// Phase 1 simplification: the composition is parsed as a YAML
// sequence of `{ id, name }` records (no Cordis Include hierarchy).
// A future phase reads it through gocordis loader so the full
// isolate-realm semantics land.
func (s *Service) Mount(actx *cordis.Context, presetID string) error {
	p, err := s.Get(presetID)
	if err != nil {
		return err
	}
	if p.Broken {
		return fmt.Errorf("agent-presets: preset %q is broken", presetID)
	}
	return mountComposition(actx, p.Path)
}
