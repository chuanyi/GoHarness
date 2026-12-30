package agentpresets

import (
	"gocordis/cordis"
)

// subscribeAdvisoryIfPresent logs a warning when an agent is created
// without a preset joined while a roster is configured. dsh parity:
// advisory only, no veto — `recompose` and ACP/SDK-server / headless
// entry points all create bare agents first.
//
// Phase 1 ships the no-op stub: agents in go-harness don't yet
// expose an AgentCreated event payload that carries preset info; the
// advisory listener lands when session-controller integration
// (Phase 2) makes that observable.
func subscribeAdvisoryIfPresent(_ *cordis.Context, _ *Service) {
	// Reserved for Phase 2 (user CRUD + the other shipped presets, manifest §2.18).
}
