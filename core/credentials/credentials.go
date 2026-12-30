// Package credentials is the Go port of @deepseek-ai/dsh-credentials: the
// credential-reference capability seam (ctx service "credentials").
//
// Settings and composition files carry *references* to secrets —
// environment-variable names such as DEEPSEEK_API_KEY — while a provider owns
// the actual values and their storage. Consumers resolve a reference once per
// operation, so a changed credential reaches the next operation without any
// plugin restart, and configuration surfaces describe a reference without
// ever seeing its value.
//
// Go scope: only the CredentialRef half of the dsh seam is ported. The
// CredentialKey / grant-record half (authorization grants, read-modify-write
// under a cross-process lock) has no consumer in go-harness yet and is
// deferred with the pi-ai adapter port.
package credentials

import (
	"fmt"
	"regexp"

	"gocordis/cordis"
)

// refPattern is the reference grammar: a POSIX shell identifier (dsh
// REF_PATTERN). The `/` in a CredentialKey is what keeps the two key spaces
// disjoint; go-harness has no key space yet, but the grammar stays strict so
// a later port cannot collide.
var refPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Ref is a validated reference to one credential (dsh CredentialRef brand).
type Ref string

// IsRefName reports whether value could name a reference at all. Consumers
// that receive environment-variable names from elsewhere (a provider
// library's ambient discovery, a hook payload) ask this before resolving: a
// name outside the grammar has no reference to miss and reads as "not set"
// rather than as an error (dsh isCredentialRefName).
func IsRefName(value string) bool { return refPattern.MatchString(value) }

// NewRef brands a raw string as a Ref (dsh credentialRef).
func NewRef(value string) (Ref, error) {
	if !IsRefName(value) {
		return "", fmt.Errorf("credentials: ref %q must match %s", value, refPattern.String())
	}
	return Ref(value), nil
}

// Resolved is one resolved credential value and the source layer that
// supplied it (dsh ResolvedCredential). Source is provider-defined; the local
// provider uses "env", "file", "project-env", and "user-env".
type Resolved struct {
	Value  string
	Source string
}

// Info holds presence and writability facts for one reference, safe for
// configuration UIs — never the value (dsh CredentialInfo). It crosses the
// Remote wire.
type Info struct {
	// Configured reports whether resolving the reference would return a value.
	Configured bool `json:"configured"`
	// Source is the layer currently supplying the value; empty while
	// unconfigured.
	Source string `json:"source,omitempty"`
	// Writable reports whether the active provider can write this reference.
	Writable bool `json:"writable"`
}

// Provider is the abstract credential service (dsh CredentialProvider, the
// CredentialRef half). One seam-wide rule binds it: an empty stored value is
// absent everywhere — Resolve skips it, Describe reports it unconfigured — so
// a blank never masquerades as a configured secret.
type Provider interface {
	// Resolve returns one reference's current value. Resolution is per call:
	// consumers re-resolve at each operation and must not cache across
	// operations. ok is false while the reference is unconfigured.
	Resolve(ref Ref) (resolved Resolved, ok bool)

	// Describe reports configured state, supplying source, and writability
	// for one reference without exposing the value.
	Describe(ref Ref) Info

	// Set durably stores one non-empty value in the provider-managed writable
	// source. It rejects while a read-only source shadows the reference (the
	// write would appear to succeed while resolution keeps returning the
	// shadowing value) and rejects an empty value (use Unset).
	Set(ref Ref, value string) error

	// Unset removes one reference from the provider-managed writable source;
	// removing an absent reference is a no-op. It rejects while a read-only
	// source shadows the reference, like Set.
	Unset(ref Ref) error
}

// ReferenceUpdated fires after a committed change to a provider-managed
// credential source: a Set, an Unset, or an external edit observed in storage
// (dsh credentials/reference-updated, emit). Ambient process-environment
// changes are not observable and never emit. Listener failures are contained
// by the dispatcher and cannot veto the committed operation.
//
// Kept as an alias of RecordUpdated for backward compatibility with the
// pre-v0.1.5-rc.2 frontend. dsh renamed the canonical emit to
// `credentials/record-updated` when the seam split into two halves
// (reference vs record); go-harness previously shipped the reference half
// only, so the old wire name was the only one emitted. Now both events
// fire on every committed change so consumers subscribed to either name
// continue to see updates.
var ReferenceUpdated = cordis.NewEmitEvent[Ref]("credentials/reference-updated")

// RecordUpdated is the canonical credentials-change emit added in dsh
// v0.1.5-rc.2. Wire shape mirrors ReferenceUpdated (a single Ref payload).
// Fires on the same commit path as ReferenceUpdated; consumers should
// subscribe to whichever name their version of the front-end expects.
var RecordUpdated = cordis.NewEmitEvent[Ref]("credentials/record-updated")

// Of returns the credentials service from ctx, if a provider is mounted.
func Of(ctx *cordis.Context) (Provider, bool) {
	return cordis.GetAs[Provider](ctx, "credentials")
}

// Resolve is a convenience over Of + Provider.Resolve for an unvalidated
// name: an out-of-grammar name, an absent service, or an unconfigured
// reference all read as "not set" (value "", ok false). Adapters call this to
// keep an os.Getenv fallback path one branch away.
func Resolve(ctx *cordis.Context, name string) (value string, source string, ok bool) {
	provider, has := Of(ctx)
	if !has {
		return "", "", false
	}
	return ResolveWith(provider, name)
}

// ResolveWith is Resolve against an explicit provider (for callers that hold
// one directly, and for tests). An out-of-grammar name or an unconfigured
// reference read as "not set".
func ResolveWith(provider Provider, name string) (value string, source string, ok bool) {
	if provider == nil || !IsRefName(name) {
		return "", "", false
	}
	r, found := provider.Resolve(Ref(name))
	if !found {
		return "", "", false
	}
	return r.Value, r.Source, true
}
