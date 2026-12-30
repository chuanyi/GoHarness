package agent

import (
	"gocordis/cordis"

	agentpresets "go-harness/core/agent-presets"
)

// MountPresetIfRequestedForTest exposes the package-private
// mountPresetIfRequested for the _test package. Production callers
// go through CreateWith which invokes it directly.
func MountPresetIfRequestedForTest(actx *cordis.Context, opts CreateAgentOptions) (resolvedPresetID, headerPreset string, disposer func() error, err error) {
	return mountPresetIfRequested(actx, opts)
}

// mountPresetIfRequested resolves the preset id (explicit → settings
// default → bare) and calls agentPresets.Mount on the agent-scoped
// context. dsh parallel: api/session-controller/src/agent.ts
// composeAgent().
//
// Returns:
//   - resolvedPresetID: the explicit-or-default preset id chosen (empty
//     when bare).
//   - headerPreset: same as resolvedPresetID (Phase 2 stamps this
//     onto Session.Header().AgentPreset for the projection cell).
//   - disposer: clean-up function to run at agent disposal (nil when
//     no preset was joined).
//   - err: Mount failure (the caller rolls back the agent).
//
// Phase 2 adaptation: the host composition already mounts every row
// the standard preset would install. Re-mounting each row on every
// agent would duplicate-register and fail cordis's plugin tree. We
// gate Mount behind a "primary plugin already provided" check: if the
// agent-scoped context already has the marker plugin (`tools`),
// skip Mount and report bare. The dsh pattern requires the host rows
// to be `disabled: true` in cordis.yml — that lives in a follow-up
// cordis.yml sweep that lands after Phase 2 is fully wired.
func mountPresetIfRequested(actx *cordis.Context, opts CreateAgentOptions) (resolvedPresetID, headerPreset string, disposer func() error, err error) {
	presetID := opts.AgentPreset
	if presetID == "" {
		// No explicit preset; resolve default from settings.
		if v, ok := cordis.GetAs[*agentpresets.Service](actx, agentpresets.ServiceName); ok {
			presetID = v.Default()
		}
	}
	if presetID == "" {
		// Bare agent — no preset joined. dsh parity: the advisory
		// warning fires when a roster is configured but no preset is
		// chosen (Phase 2 wiring of subscribeAdvisoryIfPresent).
		return "", "", nil, nil
	}
	// Resolve the registry.
	v, ok := cordis.GetAs[*agentpresets.Service](actx, agentpresets.ServiceName)
	if !ok {
		// Service not mounted; treat as bare (Phase 2 wiring of the
		// cordis.Inject is documented as required when an agent
		// should follow a preset).
		return presetID, presetID, nil, nil
	}
	// Host-mount short-circuit: if the agent-scoped context already has
	// the marker plugin (the host composition provided it), skip
	// Mount. Once Phase 2's cordis.yml sweep disables the host
	// rows, this check flips to false and Mount runs.
	if _, hasMarker := cordis.GetAs[any](actx, "tools"); hasMarker {
		return presetID, presetID, nil, nil
	}
	// Mount on the agent-scoped context. Mount failure rolls back
	// the entire creation per the dsh invariant.
	if err := v.Mount(actx, presetID); err != nil {
		return presetID, presetID, nil, err
	}
	// Return a no-op disposer: actx disposal tears down every plugin
	// mounted on it. dsh's standing-mount optimization isn't replicated
	// (Phase 2 simplification).
	return presetID, presetID, func() error { return nil }, nil
}
