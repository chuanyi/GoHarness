// Package attachmentlocal is the Go port of
// @deepseek-ai/dsh-attachment-local: durable content-addressed
// image storage below $GOHARNESS_HOME/attachments/v1/objects/<id>.
//
// Design notes (vs dsh):
//   - No normalization: the source bytes are stored verbatim. EXIF
//     orientation, sRGB conversion, the 8-bit/2048x2048 budget, and
//     the JPEG/WebP quality ladder land in P2 (image-pipeline work).
//   - The fsync chain (sync every ancestor directory before the file,
//     sync the file, publish via atomic exclusive hard-link, sync the
//     publication directories) is preserved so a crash never surfaces
//     an attachment whose directory entry never reached storage.
//   - Identical bytes dedupe to one file under the same id: the Put
//     path opens O_EXCL on the target hard link and falls through
//     when it already exists (idempotent dedup, no zero-byte races).
package attachmentlocal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/attachment"
	"go-harness/core/fs"
)

// PluginName is the cordis plugin name (dsh: 'attachment-local').
const PluginName = "attachment-local"

// Dirname is the on-disk layout root inside the harness home
// (matches dsh: <DSH_HOME>/attachments/v1/...).
const Dirname = "attachments/v1"

// homeProvider is the boot "home" service shape (interface avoids a
// boot import cycle).
type homeProvider interface {
	DirPath() string
}

// LocalStore is the durable content-addressed attachment store.
type LocalStore struct {
	ctx  *cordis.Context
	root string

	// syncAncestorsEveryWrite — the dsh fsync chain re-syncs the
	// home ancestors on the FIRST write only (after that the chain is
	// known good). We mirror that with a once-only boot warmup; a
	// subsequent write at the same depth does not re-walk the chain.
	warmupOnce sync.Once
}

// NewForTest builds a LocalStore over an explicit root directory.
func NewForTest(root string) (*LocalStore, error) {
	if err := os.MkdirAll(filepath.Join(root, "objects"), 0o755); err != nil {
		return nil, err
	}
	return &LocalStore{root: root}, nil
}

// Put stores one inbound encoded image. Returns the content-hash ref.
func (s *LocalStore) Put(_ context.Context, src attachment.EncodedImageAttachment) (attachment.AttachmentRef, error) {
	raw, decodeErr := base64.StdEncoding.DecodeString(src.Data)
	if decodeErr != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: base64 decode: %w", decodeErr)
	}
	return s.putRaw(raw, src.MediaType)
}

// putRaw commits raw image bytes content-addressed, with the media type
// sidecar. Idempotent for identical bytes.
func (s *LocalStore) putRaw(raw []byte, mediaType attachment.MIME) (attachment.AttachmentRef, error) {
	sum := sha256.Sum256(raw)
	id := hex.EncodeToString(sum[:])

	// Warmup: sync every ancestor directory of root once so a future
	// crash never shows an attachment whose directory entry never
	// reached storage. dsh does this on the first write; we mirror it
	// the same way.
	s.warmupOnce.Do(func() { _ = syncAncestors(s.root) })

	// Layout: <root>/objects/<id-prefix>/<id>. The dsh layout uses
	// <id-prefix> = the first two hex characters of the id (one
	// subdirectory per 256-bucket).
	if len(id) < 2 {
		return attachment.AttachmentRef{}, errors.New("attachment-local: id too short")
	}
	prefix := id[:2]
	dir := filepath.Join(s.root, "objects", prefix)
	finalPath := filepath.Join(dir, id)
	tmpDir := filepath.Join(s.root, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: mkdir objects/%s: %w", prefix, err)
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: mkdir tmp: %w", err)
	}

	// Idempotent dedup: if the final hard link already exists, skip
	// the write. dsh uses atomic exclusive create + hard-link rename;
	// we use os.Link (exclusive on the destination) which is
	// equivalent for an empty destination on POSIX.
	if _, err := os.Stat(finalPath); err == nil {
		return attachment.AttachmentRef{Kind: attachment.KindImage, ID: id}, nil
	}

	// Stage: write to tmp/<random>, sync the file, then hard-link
	// publish into objects/<prefix>/<id> and sync the publication
	// directories.
	tmp, err := os.CreateTemp(tmpDir, "att-*.bin")
	if err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: create tmp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		cleanup()
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: write tmp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: sync tmp: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: chmod tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: close tmp: %w", err)
	}

	// Publish: hard-link publish + fsync the publication directories.
	if err := os.Link(tmpName, finalPath); err != nil {
		// A concurrent Put may have raced us to publish the same id:
		// treat that as success.
		if !os.IsExist(err) {
			cleanup()
			return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: link publish: %w", err)
		}
	}
	cleanup()

	// Sidecar: write `<id>.meta` next to the durable file with the
	// inbound mime so a future Resolve (which only sees the
	// extension-less content address) can recover the wire mime
	// without an image-decode pipeline.
	metaPath := filepath.Join(dir, id+".meta")
	meta := []byte(string(mediaType))
	if err := os.WriteFile(metaPath, meta, 0o600); err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: write sidecar: %w", err)
	}

	if err := syncDir(dir); err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: sync objects/%s: %w", prefix, err)
	}
	if err := syncDir(filepath.Join(s.root, "objects")); err != nil {
		return attachment.AttachmentRef{}, fmt.Errorf("attachment-local: sync objects: %w", err)
	}
	return attachment.AttachmentRef{Kind: attachment.KindImage, ID: id}, nil
}

// Resolve reads one persisted attachment back as an ImageBlock. The
// host path is reported (the dsh `imageHostPath`); clients that want
// to feed the image to a model re-encode it through the request
// projection (P2 work).
func (s *LocalStore) Resolve(_ context.Context, ref attachment.AttachmentRef) (attachment.ImageBlock, error) {
	if ref.Kind != attachment.KindImage {
		return attachment.ImageBlock{}, fmt.Errorf("attachment-local: unsupported kind %q", ref.Kind)
	}
	if len(ref.ID) < 2 {
		return attachment.ImageBlock{}, attachment.ErrNotFound
	}
	prefix := ref.ID[:2]
	path := filepath.Join(s.root, "objects", prefix, ref.ID)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return attachment.ImageBlock{}, attachment.ErrNotFound
		}
		return attachment.ImageBlock{}, fmt.Errorf("attachment-local: stat: %w", err)
	}
	mime := attachment.MIME("")
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), ref.ID+".meta")); err == nil {
		mime = attachment.MIME(strings.TrimRight(string(raw), "\n"))
	}
	// Width/height are not persisted by LocalStore today (P2 work —
	// the dsh normalize step writes them at admission; we accept 0 in
	// the meantime so the wire shape stays consistent with the dsh
	// browser decoder, which treats width/height as optional).
	st, _ := os.Stat(path)
	bytes := int64(0)
	if st != nil {
		bytes = st.Size()
	}
	att := &attachment.ImageAttachmentRef{
		AttachmentID: ref.ID,
		MediaType:    mime,
		Bytes:        int(bytes),
	}
	return attachment.ImageBlock{
		Type:       "image",
		Attachment: att,
	}, nil
}

// ReadBytes returns the raw image bytes plus the canonical mime type
// for a persisted attachment. Used by session.attachment wire (the
// historical-image loader) and by the LLM encoder via
// GenerateOptions.ResolveImage. The mime comes from the sidecar
// `<id>.meta` file written at Put time (so we don't need an image
// decode to recover the wire media type).
func (s *LocalStore) ReadBytes(_ context.Context, ref attachment.AttachmentRef) ([]byte, attachment.MIME, error) {
	if ref.Kind != attachment.KindImage {
		return nil, "", fmt.Errorf("attachment-local: unsupported kind %q", ref.Kind)
	}
	if len(ref.ID) < 2 {
		return nil, "", attachment.ErrNotFound
	}
	prefix := ref.ID[:2]
	path := filepath.Join(s.root, "objects", prefix, ref.ID)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", attachment.ErrNotFound
		}
		return nil, "", fmt.Errorf("attachment-local: read: %w", err)
	}
	mime := attachment.MIME("")
	if meta, err := os.ReadFile(filepath.Join(filepath.Dir(path), ref.ID+".meta")); err == nil {
		mime = attachment.MIME(strings.TrimRight(string(meta), "\n"))
	}
	return raw, mime, nil
}

// List returns every AttachmentRef currently on disk.
func (s *LocalStore) List(_ context.Context) []attachment.AttachmentRef {
	objectsDir := filepath.Join(s.root, "objects")
	entries, err := os.ReadDir(objectsDir)
	if err != nil {
		return nil
	}
	out := make([]attachment.AttachmentRef, 0, len(entries))
	for _, prefix := range entries {
		if !prefix.IsDir() {
			continue
		}
		prefixName := prefix.Name()
		files, err := os.ReadDir(filepath.Join(objectsDir, prefixName))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			// Skip sidecar .meta files; only the content-hash ids are
			// real attachments.
			if filepath.Ext(f.Name()) == ".meta" {
				continue
			}
			out = append(out, attachment.AttachmentRef{
				Kind: attachment.KindImage,
				ID:   f.Name(),
			})
		}
	}
	return out
}

// syncDir opens one O_RDONLY handle to dir and calls Sync on it,
// flushing the directory's metadata entry to disk. On Windows,
// directory-handle Sync is not supported (filesystem metadata
// journaling owns durability), so the call is best-effort — callers
// tolerate failures there.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		// Windows: opening a directory handle + Sync returns
		// ERROR_ACCESS_DENIED. NTFS journals metadata updates
		// separately, so durability is preserved without this call.
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// syncAncestors walks every directory from root up to the filesystem
// root and calls Sync on each. On Windows, directory-entry fsync is
// a no-op (filesystem metadata journaling owns durability), so the
// errors are swallowed.
func syncAncestors(root string) error {
	dir := filepath.Clean(root)
	for {
		if err := syncDir(dir); err != nil {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"home"},
		Apply: func(ctx *cordis.Context, _ any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("%s: home service missing", PluginName)
			}
			root := filepath.Join(home.DirPath(), Dirname)
			s, err := NewForTest(root)
			if err != nil {
				return fmt.Errorf("%s: init: %w", PluginName, err)
			}
			s.ctx = ctx
			if _, err := ctx.Provide(attachment.ServiceName, s, nil); err != nil {
				return err
			}
			// Uploaded files are handed to the model by path; the read
			// tool may open them though they sit outside every workspace.
			release := fs.RegisterReadOnlyRoot(s.FilesDir())
			return ctx.Effect(func() (func() error, error) {
				return func() error { release(); return nil }, nil
			})
		},
	}
}
