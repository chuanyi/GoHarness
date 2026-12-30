// Package fsobservationpolicy is the Go port of
// @deepseek-ai/dsh-fs-observation-policy: the observed-state gate
// that requires an agent to read a file before overwriting or editing
// it, and rejects a mutation when the file has changed since the
// read. A read of a missing path authorizes guarded creation.
//
// The policy owns no service and performs no I/O. Its only state is a
// per-actor map of (target → last-observation), populated by the
// fs/observed emit listener and queried by the fs/write-intent and
// fs/edit-intent waterfall listeners. Provider-side atomic CAS
// remains the responsibility of core/fs.Local.Write; the policy
// merely tells the provider which version to expect.
//
// State lifetime is bounded by the cordis context — on plugin
// disposal the cache drops, so an HMR reload starts fresh and a
// resumed session must re-read files before guarded writes succeed
// again (mirrors dsh "a resumed session starts with no observations").
package fsobservationpolicy

import (
	"fmt"
	"sync"

	"go-harness/core/fs"
)

// ServiceName is the cordis service key (dsh ctx.fs-observation-policy
// proxy; the policy does not require consumers to fetch it — they
// simply attach event listeners, but the key lets tests assert mount).
const ServiceName = "fsobservationpolicy"

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "fs-observation-policy"

// ownerKey builds the actor's opaque observation owner key. dsh uses
// the session object as a WeakMap key; Go has no WeakMap, so a
// stable string (the agent id) is enough — one entry per agent.
//
// In the dsh session:create world, each agent has a single session,
// so the agent id uniquely identifies the actor's lifetime. When
// the same agent id is reused after a session resume, the cache
// stays populated, which mirrors the dsh policy's "no state across
// session boundaries" only if the host rebuilds the cordis context
// on resume (go-harness does — boot/boot_test.go:99 enumerates
// the services it expects to mount fresh on every boot).
func ownerKey(agentID string) string {
	return "agent:" + agentID
}

// Policy is the per-actor observed-state cache. One instance is
// shared across all agents in the process; the map keys guard
// cross-agent collisions.
type Policy struct {
	mu    sync.Mutex
	cache map[string]map[string]fs.FsObservation // owner → targetKey → observation
}

func newPolicy() *Policy {
	return &Policy{cache: map[string]map[string]fs.FsObservation{}}
}

// remember records one observation. The fs/observed listener calls
// this after every read / write / edit completed by core/fs.
func (p *Policy) remember(target fs.FsTarget, observation fs.FsObservation, agentID string) {
	if target.TargetKey == "" || agentID == "" {
		return
	}
	owner := ownerKey(agentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.cache[owner]
	if !ok {
		m = map[string]fs.FsObservation{}
		p.cache[owner] = m
	}
	m[target.TargetKey] = observation
}

// lookup returns the prior observation (if any) for one (actor, target).
// ok=false means "policy has never observed this target for this actor".
func (p *Policy) lookup(target fs.FsTarget, agentID string) (fs.FsObservation, bool) {
	owner := ownerKey(agentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.cache[owner]
	if !ok {
		return fs.FsObservation{}, false
	}
	obs, ok := m[target.TargetKey]
	return obs, ok
}

// LookupForTest is the exported twin of lookup — the test suite
// inspects the cache to assert the dsh invariants without driving
// the whole tool pipeline. Production code must not call this.
func (p *Policy) LookupForTest(targetKey, agentID string) (fs.FsObservation, bool) {
	return p.lookup(fs.FsTarget{TargetKey: targetKey}, agentID)
}

// Clear empties the cache. Useful for tests; never invoked in
// production (cordis context teardown handles disposal).
func (p *Policy) Clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache = map[string]map[string]fs.FsObservation{}
}

// PreWrite answers the fs/write-intent waterfall. dsh semantics:
//
//   - never observed  → createIfAbsent (the policy has no opinion);
//   - observed absent → createIfAbsent (the actor tried to stat a
//     missing path, so a write that creates it is fine);
//   - observed present → replaceIfVersion(observed.version).
//
// The provider enforces the version with atomic CAS; the policy
// never touches the filesystem itself.
func (p *Policy) PreWrite(target fs.FsTarget, agentID string) fs.FsWriteIntent {
	obs, seen := p.lookup(target, agentID)
	if !seen {
		return fs.FsWriteIntent{Kind: fs.IntentCreateIfAbsent}
	}
	if obs.Kind == fs.ObservationAbsent {
		return fs.FsWriteIntent{Kind: fs.IntentCreateIfAbsent}
	}
	return fs.FsWriteIntent{Kind: fs.IntentReplaceIfVersion, Version: obs.Version}
}

// PreEdit answers the fs/edit-intent waterfall. dsh semantics:
//
//   - never observed → FS_NOT_OBSERVED (the actor never read this
//     file, so the edit has nothing to anchor against);
//   - observed absent → FS_NOT_FOUND (the actor knows the file is
//     missing, so editing it makes no sense);
//   - observed present → return observed.version (the executor
//     will pass it as the version guard on the subsequent Write).
//
// PreEdit returns an *FsError so the listener can propagate the
// dsh-style veto via the waterfall error channel — listeners below
// this one never run, and the executor sees the error and skips the
// actual write.
func (p *Policy) PreEdit(target fs.FsTarget, agentID string) (*fs.FsVersion, *fs.FsError) {
	obs, seen := p.lookup(target, agentID)
	if !seen {
		return nil, &fs.FsError{
			Code:    fs.CodeFsNotObserved,
			Message: fmt.Sprintf("file %s was not observed by agent %s before edit", target.DisplayPath, agentID),
			Details: map[string]any{"path": target.DisplayPath, "agentId": agentID},
		}
	}
	if obs.Kind == fs.ObservationAbsent {
		return nil, &fs.FsError{
			Code:    fs.CodeFsNotFound,
			Message: fmt.Sprintf("file %s was observed absent; cannot edit", target.DisplayPath),
			Details: map[string]any{"path": target.DisplayPath, "agentId": agentID},
		}
	}
	v := obs.Version
	return &v, nil
}
