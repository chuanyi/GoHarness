// Package attachment seam: Store service + Plugin mount.

package attachment

import (
	"context"
	"errors"

	"gocordis/cordis"
	"gocordis/loader"
)

// ErrNotFound is returned when Resolve references an unknown id.
var ErrNotFound = errors.New("attachment: not found")

// Store is the durable image-attachment service. Implementations are
// host-owned; commands and the Web composer hold AttachmentRefs and
// ask the Store to materialize ImageBlocks when needed.
type Store interface {
	// Put persists one inbound encoded image. Returns a content-hash
	// AttachmentRef the caller can carry across events.
	Put(ctx context.Context, src EncodedImageAttachment) (AttachmentRef, error)

	// Resolve reads one persisted attachment back as an ImageBlock.
	// Returns ErrNotFound when the id has never been Put or has been
	// removed out-of-band.
	Resolve(ctx context.Context, ref AttachmentRef) (ImageBlock, error)

	// ReadBytes returns the raw image bytes plus the canonical mime
	// type. Used by the session.attachment wire method to fulfill the
	// browser's historical-image loader (dsh
	// api/session-controller/src/commands.ts:343 attachment) and by
	// the LLM encoder when an image block needs to be spliced into a
	// provider request. Returns ErrNotFound when the id has never
	// been Put.
	ReadBytes(ctx context.Context, ref AttachmentRef) ([]byte, MIME, error)

	// List returns every AttachmentRef the Store currently knows about
	// (insertion order is implementation-defined).
	List(ctx context.Context) []AttachmentRef
}

// holder lets callers reach a Store through the cordis service map
// regardless of whether the implementation is concrete or wrapped.
//
// Plugin mount is intentionally minimal: the dsh seam package owns
// the Service Definition and admission helpers; here we just publish
// the Store to the cordis context. Plugins that want to register a
// Store implementation should depend on this package and Provide the
// value at their own Apply step.

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory. The seam package is now
// a type-only seam: it does NOT call Provide, and attachment-local is
// the sole owner of the Store slot. (Earlier designs had the seam
// pre-Provide a nil sentinel so the seam plugin could "exist" in the
// dependency graph, but that conflicted with the loader's
// duplicate-Provide rejection and broke attachment-local's mount —
// see docs/migration.md §11.7.)
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(_ *cordis.Context, _ any) error {
			return nil
		},
	}
}

// Provider resolves an AttachmentRef through the ctx Store if one is
// mounted; returns nil when the service is absent or unset. Convenience
// wrapper for hosts that don't want to type-assert themselves.
func Provider(ctx *cordis.Context) Store {
	if ctx == nil {
		return nil
	}
	v, ok := ctx.Get(ServiceName)
	if !ok {
		return nil
	}
	if v == nil {
		return nil
	}
	s, ok := v.(Store)
	if !ok {
		return nil
	}
	return s
}
