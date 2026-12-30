// typert-registry: Registry methods (Register / Snapshot /
// PrivilegedMethods) and the canonical singleton construction.
//
// Aligned with dsh @deepseek-ai/dsh-typert-registry (subset — Step 6
// scope of the P0-1 Typert spine migration).
package typertregistry

import "fmt"

// Register adds one descriptor. Both the canonical form ("session.create")
// and the slash form ("session/create") are stored under the same record
// so HTTP path /api/session/create and envelope method session.create
// both resolve to the same handler.
//
// P0-1: schema field is unused; P0-3 introduces jsonschema-go validation.
func (r *Registry) Register(d *RemoteDescriptor) error {
	if d == nil {
		return fmt.Errorf("typertregistry: nil descriptor")
	}
	if d.Method == "" {
		return fmt.Errorf("typertregistry: descriptor missing Method")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byMethod[d.Method] = d
	if dot, ok := toSlash(d.Method); ok {
		r.byMethod[dot] = d
	}
	if slash, ok := toDot(d.Method); ok {
		r.byMethod[slash] = d
	}
	if d.Namespace != "" {
		r.byNamespace[d.Namespace] = append(r.byNamespace[d.Namespace], d)
	}
	return nil
}

// Snapshot returns an immutable copy for the loader + wire-shape snapshot
// test. One entry per logical descriptor (canonical method); the slash
// alias is hidden — callers needing the alias form consult byMethod
// directly via PrivilegedMethods / Methods.
func (r *Registry) Snapshot() []*RemoteDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]bool, len(r.byMethod))
	out := make([]*RemoteDescriptor, 0, len(r.byNamespace))
	// Iterate byNamespace to preserve insertion order per namespace; the
	// first descriptor for a canonical method is the one we keep.
	for _, ns := range r.byNamespace {
		for _, d := range ns {
			if seen[d.Method] {
				continue
			}
			seen[d.Method] = true
			out = append(out, d)
		}
	}
	return out
}

// Methods returns the full method-name set (both dot + slash forms), for
// the wire-shape snapshot test.
func (r *Registry) Methods() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.byMethod))
	for m := range r.byMethod {
		out = append(out, m)
	}
	return out
}

// PrivilegedMethods returns the set used by gateway.authorized (loopback-
// pinned methods). Returned map is a fresh copy so callers can mutate.
func (r *Registry) PrivilegedMethods() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]bool, len(r.byMethod))
	for _, d := range r.byMethod {
		if d.Privileged {
			// include both forms so checks succeed on either path.
			out[d.Method] = true
			if dot, ok := toSlash(d.Method); ok {
				out[dot] = true
			}
			if slash, ok := toDot(d.Method); ok {
				out[slash] = true
			}
		}
	}
	return out
}

// toSlash converts "a.b" → "a/b" if it contains a dot; returns "" + false
// otherwise.
func toSlash(s string) (string, bool) {
	if !hasDot(s) {
		return "", false
	}
	return replaceDot(s), true
}

// toDot converts "a/b" → "a.b" if it contains a slash; returns "" + false
// otherwise.
func toDot(s string) (string, bool) {
	if !hasSlash(s) {
		return "", false
	}
	return replaceSlash(s), true
}
