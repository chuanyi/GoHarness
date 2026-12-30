// Package deepseekllmapiext is the Go port of
// @deepseek-ai/dsh-deepseek-llm-api-extensions.
//
// One fiber-scoped registry that lets contributor plugins claim one
// declaration-merged top-level field on the official DeepSeek request body.
// The DeepSeek adapter consumes the registry after serializing its base
// request: each registered provider sees the exact serialized body plus the
// request's AbortSignal, returns nil when its field does not apply, and may
// attach an Accept() callback that runs after HTTP 2xx.
//
// The registry owns field ownership and lifecycle. Field semantics live with
// the owning plugin: session-log-deepseek owns `dsh_session_log`,
// plugin-package-inventory-deepseek owns `dsh_plugin_packages`, and so on.
// The provider-neutral llm / llm-pi-ai paths do not consume this registry.
package deepseekllmapiext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"go-harness/util/losslessjson"
)

// ServiceName is the cordis service key exposed as
// `ctx.deepseekLlmApiExtensions` (dsh: `deepseekLlmApiExtensions`).
const ServiceName = "deepseekLlmApiExtensions"

// JSON is any value that survives a JSON round-trip (lossless-JSON rule).
type JSON = losslessjson.Value

// ExtensionRequest is the immutable, exact-serialized base request a provider
// prepares its field from (dsh DeepSeekLlmApiExtensionRequest).
type ExtensionRequest struct {
	// Body is the base DeepSeek request body before extension fields merge.
	Body map[string]JSON
	// SessionID, when set, identifies the session that owns this model
	// request (dsh sessionId).
	SessionID string
	// Purpose classifies auxiliary calls when present
	// (dsh purpose: 'compaction' | 'session-title').
	Purpose string
	// Signal cancels provider preparation. Providers must stop promptly
	// after the signal aborts (dsh AbortSignal). Nil falls back to ctx.
	Signal context.Context
}

// PreparedField is one provider's prepared value plus its optional post-2xx
// commit (dsh PreparedDeepSeekLlmApiExtension).
type PreparedField struct {
	Value JSON
	// Accept, when non-nil, runs after HTTP 2xx (dsh accept()).
	Accept func() error
}

// Provider prepares one field for an exact serialized request. It returns
// (nil, nil) when the field has no value for that request (dsh provider
// contract: "or undefined when this request has no value for it").
type Provider func(req ExtensionRequest) (*PreparedField, error)

// registryEntry pairs a provider with the disposer that owns it. Two
// providers on the same field is never allowed while both are live; the
// disposer that successfully Registered the field is the one that releases
// it.
type registryEntry struct {
	id       uint64 // monotonically increasing; matches the disposing registration
	provider Provider
}

// Registry is the fiber-scoped owner of independently claimed top-level
// DeepSeek request fields.
type Registry struct {
	mu        sync.Mutex
	providers map[string]registryEntry
	nextID    atomic.Uint64
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]registryEntry{}}
}

// Register reserves `field` for `provider`. The returned disposer releases
// the field, but only if `provider` still owns it (a re-Register after
// dispose is allowed and keeps the field for the new owner). A duplicate or
// malformed field name fails synchronously.
func (r *Registry) Register(field string, provider Provider) (func() error, error) {
	if field == "" || strings.TrimSpace(field) != field {
		return nil, fmt.Errorf("deepseek-llm-api-extensions: field must be a non-blank trimmed string")
	}
	if provider == nil {
		return nil, fmt.Errorf("deepseek-llm-api-extensions: provider must not be nil")
	}
	id := r.nextID.Add(1)
	r.mu.Lock()
	if _, dup := r.providers[field]; dup {
		r.mu.Unlock()
		return nil, fmt.Errorf("deepseek-llm-api-extensions: field %q is already registered", field)
	}
	r.providers[field] = registryEntry{id: id, provider: provider}
	r.mu.Unlock()
	return func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		cur, ok := r.providers[field]
		if !ok || cur.id != id {
			return nil
		}
		delete(r.providers, field)
		return nil
	}, nil
}

// PreparedExtensions is the result of preparing every registered field for
// one request (dsh PreparedDeepSeekLlmApiExtensions).
type PreparedExtensions struct {
	// Fields are detached top-level fields to merge into the base request.
	Fields map[string]JSON
	// acceptCallbacks are the captured post-2xx callbacks.
	acceptCallbacks []func() error
	once            sync.Once
	err             error
}

// FieldsMap returns the detached field map.
func (p *PreparedExtensions) FieldsMap() map[string]JSON {
	if p == nil {
		return nil
	}
	return p.Fields
}

// Accept runs every captured post-2xx callback once. Concurrent calls share
// the same settlement (dsh accept() idempotence).
func (p *PreparedExtensions) Accept() error {
	if p == nil {
		return nil
	}
	p.once.Do(func() {
		var errs []error
		for _, fn := range p.acceptCallbacks {
			if fn == nil {
				continue
			}
			if err := fn(); err != nil {
				errs = append(errs, err)
			}
		}
		switch len(errs) {
		case 0:
			p.err = nil
		case 1:
			p.err = errs[0]
		default:
			p.err = errors.Join(errs...)
		}
	})
	return p.err
}

// Prepare snapshots every registered provider, prepares each concurrently
// under the request's signal, freezes detached JSON values, and returns
// the fields plus a joint Accept() transaction.
//
// Provider preparation failures reject before HTTP dispatch. A prepared
// operation retains the providers it captured even if HMR removes their
// registrations before HTTP acceptance (dsh: prepared retains captured
// providers).
func (r *Registry) Prepare(ctx context.Context, req ExtensionRequest) (*PreparedExtensions, error) {
	if req.Signal == nil {
		req.Signal = ctx
	}
	if err := req.Signal.Err(); err != nil {
		return nil, err
	}

	// Snapshot under lock so concurrent Register/Dispose don't race the
	// iteration.
	r.mu.Lock()
	snapshot := make([]registryEntry, 0, len(r.providers))
	keys := make([]string, 0, len(r.providers))
	for f, e := range r.providers {
		keys = append(keys, f)
		snapshot = append(snapshot, e)
	}
	r.mu.Unlock()

	type prepared struct {
		field   string
		value   JSON
		acc     func() error
		skipped bool
	}
	results := make([]prepared, len(snapshot))
	prepErrs := make([]error, len(snapshot))

	var wg sync.WaitGroup
	wg.Add(len(snapshot))
	for i := range snapshot {
		_, entry := i, snapshot[i]
		field := keys[i]
		go func() {
			defer wg.Done()
			res, err := entry.provider(req)
			if err != nil {
				prepErrs[i] = err
				return
			}
			if res == nil {
				results[i] = prepared{field: field, skipped: true}
				return
			}
			results[i] = prepared{
				field: field,
				value: freezeJSON(cloneJSON(res.Value)),
				acc:   res.Accept,
			}
		}()
	}

	// Wait for providers or for cancellation.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-req.Signal.Done():
		// Best-effort: wait for in-flight providers to finish so we don't
		// leak goroutines writing into the results slice after we return.
		<-done
		return nil, req.Signal.Err()
	}

	// Surface the first preparation error (dsh: Promise.all rejects on
	// the first failure; remaining providers' results are discarded).
	for _, e := range prepErrs {
		if e != nil {
			return nil, e
		}
	}

	// Assemble detached fields and accept callbacks. nil-valued entries
	// without an Accept callback contribute nothing.
	fields := make(map[string]JSON, len(results))
	cbs := make([]func() error, 0, len(results))
	for _, r := range results {
		if r.skipped {
			continue
		}
		if r.value != nil {
			fields[r.field] = r.value
		}
		if r.acc != nil {
			cbs = append(cbs, r.acc)
		}
	}
	return &PreparedExtensions{
		Fields:          fields,
		acceptCallbacks: cbs,
	}, nil
}

// cloneJSON returns a deep copy safe for mutation by the caller (dsh uses
// structuredClone; we walk the value tree ourselves).
func cloneJSON(v JSON) JSON {
	switch x := v.(type) {
	case map[string]JSON:
		out := make(map[string]JSON, len(x))
		for k, vv := range x {
			out[k] = cloneJSON(vv)
		}
		return out
	case []JSON:
		out := make([]JSON, len(x))
		for i, vv := range x {
			out[i] = cloneJSON(vv)
		}
		return out
	default:
		return v
	}
}

// freezeJSON recursively walks every nested map / slice so the result is
// safe to share with providers that might still hold a reference (dsh:
// Object.freeze over the structuredClone result; Go has no equivalent, so
// we rely on the documented contract).
func freezeJSON(v JSON) JSON {
	switch x := v.(type) {
	case map[string]JSON:
		for k, vv := range x {
			x[k] = freezeJSON(vv)
		}
	case []JSON:
		for i, vv := range x {
			x[i] = freezeJSON(vv)
		}
	}
	return v
}
