package typertgateway

// Typed RPC dispatch (docs/testing.md §4.3).
//
// The plain Handler signature still exists for controllers that prefer to
// decode the payload themselves; RegisterTyped[T] layers a typed envelope
// decoder on top so most controllers can write business logic without
// repeating the same two-shape `args.request`/top-level fallback dance.
//
// The decoder accepts the two shapes the front-end currently emits:
//
//  1. `{args:{request:{...}}}` — the typed-remote form the new client-connection
//     emits (see dsh client/connection envelope).
//  2. top-level `{...}` — the legacy form that older callsites and CLI tests
//     emit.
//
// Both shapes must satisfy Go json semantics; missing fields are zero
// values. The decoder never errors on envelope shape alone — it only errors
// when neither shape produces a valid decode of the typed struct.
//
// Failure semantics:
//   - decoder error       → gateway.RpcErr(CodeBadRequest, ...)   (handler never runs)
//   - handler returns *RpcError → caller-visible error envelope      (existing path)
//   - handler returns (any, nil) → caller-visible {ok:true, value:any} (existing path)

import (
	"encoding/json"
	"reflect"
	"strings"

	"gocordis/cordis"
)

// TypedHandler is one unary RPC whose payload is already decoded into T.
type TypedHandler[T any] func(ctx *cordis.Context, req T) (any, *RpcError)

// RegisterTyped installs one typed unary method. The dispatcher decodes
// the payload before calling h; the handler signature has no envelope
// boilerplate.
//
// Both `a.b` and `a/b` aliases are stored (same as Register) so go-harness
// dot-form and web-dist slash-form wire both reach this handler.
//
// As a side effect, the JSON-tag parameter field names of T are extracted
// via reflection and recorded under g.methodSpecs[canonical(method)] so the
// contract_dump build-tag test can emit a per-method parameters:[] list.
// This closed the Phase B wire-diff false-positive loop (37 spurious shape
// mismatches all caused by the Go contract extractor not introspecting
// request struct json tags).
func RegisterTyped[T any](g *Gateway, method string, h TypedHandler[T]) {
	wrap := func(ctx *cordis.Context, payload json.RawMessage) (any, *RpcError) {
		var req T
		if err := DecodeEnvelope(payload, &req); err != nil {
			return nil, RpcErr(CodeBadRequest, err.Error(), nil)
		}
		return h(ctx, req)
	}
	g.Register(method, wrap)
	// Record the parameter field names keyed by the canonical slash form
	// (Register stored three aliases; we want exactly one entry in the map).
	g.recordMethodSpec(method, jsonTagFields[T]())
}

// recordMethodSpec stores the parameter list under the canonical slash
// form. Plain Register() callers do not invoke this; their method appears
// in Methods() with parameters:[].
func (g *Gateway) recordMethodSpec(method string, params []string) {
	canonical := strings.ReplaceAll(method, ".", "/")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.methodSpecs == nil {
		g.methodSpecs = map[string][]string{}
	}
	if _, exists := g.methodSpecs[canonical]; exists {
		// Duplicate registration (rare — only happens if a controller
		// double-registers). Keep the first; the second would override
		// the same handler in g.methods anyway.
		return
	}
	g.methodSpecs[canonical] = params
}

// jsonTagFields returns the JSON-tag field names of struct T, in declaration
// order. Unexported fields and fields tagged `json:"-"` are skipped. Pointer
// and slice element types are inspected one level deep (covers
// `*Foo `json:"foo"“ and `[]Bar `json:"bars"“); deeper nesting is rare in
// request structs and is reported as the field name only.
//
// For non-struct T the function returns nil (the handler signature uses a
// scalar / map type — uncommon; record nothing rather than fabricate a
// field list).
func jsonTagFields[T any]() []string {
	var zero T
	t := reflect.TypeOf(zero)
	if t == nil {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	return appendJSONFields(make([]string, 0, t.NumField()), t)
}

// appendJSONFields appends struct t's JSON field names. An untagged embedded
// struct contributes its own fields in place, exported or not, as
// encoding/json promotes them (goal-controller's goalScope, llm-controller's
// llm.ModelDiscoveryRequest).
func appendJSONFields(out []string, t reflect.Type) []string {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.SplitN(tag, ",", 2)[0]
		if f.Anonymous && name == "" {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				out = appendJSONFields(out, ft)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out = append(out, name)
	}
	return out
}

// DecodeEnvelope unmarshals payload into dst, trying three envelope shapes
// in order:
//
//  1. `{args:{request:{...}}}` — the typed-remote "request wrapper" form
//     (e.g. session.create, agentPresets.read, etc. — all params declare
//     wire: "request" so the encoder groups them under one nested object).
//     Some methods mix this with flat siblings — one param declares its
//     own wire key while another groups the rest under wire:"request"
//     (terminal/create: `{args:{agentId:"...",request:{id,cols,rows,
//     shellPath}}}` — agentId is a separate positional param, not a
//     TerminalCreateRequest field). This branch unmarshals `args` itself
//     into dst FIRST (populates any such siblings; harmless no-op when
//     none exist) before layering `args.request` on top, so both
//     conventions decode correctly regardless of which one a given
//     method uses. Missing this cost terminal/create its agentId
//     silently (zero-value, no decode error) — see
//     TestDecodeEnvelope_ArgsRequestWithFlatSibling.
//  2. `{args:{...}}` — the typed-remote "flat args" form (e.g.
//     directoryPicker.list, commands.execute — each param declares a
//     distinct wire key, so the encoder spreads them as siblings under
//     args). Discovered after directory-picker-browse landed and every
//     typed-remote call returned `Path == ""`: the encoder wasn't producing
//     the args.request shape for directoryPicker, only the flat one.
//  3. top-level `{...}` — legacy / hand-written callsites that bypass
//     the typed-remote envelope.
//
// Shapes are tried in this order and the dispatcher returns at the first
// shape whose unmarshal succeeds. Shape 2 is only tried when args.request is
// absent — when args.request is present but type-mismatches, Shape 2 would
// otherwise "succeed" with zero values (a JSON decode of a wrapper object
// whose keys don't match the target struct yields no error and no fields
// populated), silently swallowing the actual mismatch. The test
// TestDecodeEnvelope_ArgsRequestTypeMismatchFallsBackToTopLevel pins this.
func DecodeEnvelope(payload json.RawMessage, dst any) error {
	if len(payload) == 0 {
		return nil
	}
	var wrapper struct {
		Args json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(payload, &wrapper); err == nil && len(wrapper.Args) > 0 {
		var requestOnly struct {
			Request json.RawMessage `json:"request"`
		}
		if err := json.Unmarshal(wrapper.Args, &requestOnly); err == nil && len(requestOnly.Request) > 0 {
			// args.request is present — try it; on type mismatch fall
			// straight through to the top-level fallback (Shape 3) so a
			// hand-written caller that built a top-level struct still wins.
			//
			// Some typed-remote calls mix the two args conventions: one
			// parameter declares wire:"request" (grouping several DTO
			// fields under `args.request`) while another declares its own
			// flat wire key as a SIBLING of `request` under `args` (e.g.
			// terminal/create: `{args:{agentId:"...", request:{id,cols,
			// rows,shellPath}}}` — agentId is its own param, not part of
			// TerminalCreateRequest). Decoding only `requestOnly.Request`
			// silently drops that sibling, leaving e.g. AgentID at its
			// zero value with no error — the resulting record then gets
			// filed under the wrong (empty-string) owner bucket. Folding
			// `wrapper.Args` in first (best-effort; its lone unknown key
			// is `request`, which no target struct declares, so this is a
			// no-op when siblings are actually absent) and layering the
			// request-shaped fields on top gets both regardless of which
			// convention a given method actually uses.
			_ = json.Unmarshal(wrapper.Args, dst)
			if err := json.Unmarshal(requestOnly.Request, dst); err == nil {
				return nil
			}
		} else {
			// args.request is absent — typed-remote flat-args shape: each
			// param's wire key lives directly under args. (E.g.
			// directoryPicker.list → {args:{path:"..."}}.)
			if err := json.Unmarshal(wrapper.Args, dst); err == nil {
				return nil
			}
		}
	}
	// Shape 3: top-level fallback (hand-written callers / legacy shape).
	return json.Unmarshal(payload, dst)
}
