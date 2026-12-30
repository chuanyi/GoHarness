package attachmentlocal

// Verbatim file storage (dsh attachment-local file-store.ts): bytes are
// streamed into a temp file while hashed, published once as the
// content-addressed object <root>/file-objects/<aa>/<sha256>, then aliased
// read-only at <root>/files/<aa>/<sha256>/<leaf name> — the path the model
// is told to read.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"go-harness/core/attachment"
)

var fileIDPattern = regexp.MustCompile(`^sha256:([a-f0-9]{64})$`)

// FilesDir is the directory holding every stored file's read-only alias.
func (s *LocalStore) FilesDir() string { return filepath.Join(s.root, "files") }

func (s *LocalStore) fileObjectPath(sum string) string {
	return filepath.Join(s.root, "file-objects", sum[:2], sum)
}

// storedFilePath is dsh storedFilePath; it rejects a ref whose id or
// name is not in canonical form (so a forged ref cannot escape).
func (s *LocalStore) storedFilePath(ref attachment.FileAttachmentRef) (string, error) {
	m := fileIDPattern.FindStringSubmatch(ref.AttachmentID)
	if m == nil || ref.Name != attachment.FileLeafName(ref.Name) {
		return "", fmt.Errorf("%w: invalid file attachment reference", attachment.ErrNotFound)
	}
	return filepath.Join(s.FilesDir(), m[1][:2], m[1], ref.Name), nil
}

// SaveFile implements attachment.FileStore.
func (s *LocalStore) SaveFile(ctx context.Context, r io.Reader, name string) (attachment.FileAttachmentRef, error) {
	s.warmupOnce.Do(func() { _ = syncAncestors(s.root) })
	tmpDir := filepath.Join(s.root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return attachment.FileAttachmentRef{}, fmt.Errorf("attachment-local: mkdir tmp: %w", err)
	}
	tmp, err := os.CreateTemp(tmpDir, "file-*.bin")
	if err != nil {
		return attachment.FileAttachmentRef{}, fmt.Errorf("attachment-local: create tmp: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), readerWithContext{ctx, r})
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return attachment.FileAttachmentRef{}, fmt.Errorf("attachment-local: write file: %w", err)
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	ref := attachment.FileAttachmentRef{
		AttachmentID: "sha256:" + sum,
		Name:         attachment.FileLeafName(name),
		Bytes:        n,
	}

	object := s.fileObjectPath(sum)
	if err := publishOnce(tmpName, object); err != nil {
		return attachment.FileAttachmentRef{}, err
	}
	alias, _ := s.storedFilePath(ref)
	if err := publishOnce(object, alias); err != nil {
		return attachment.FileAttachmentRef{}, err
	}
	return ref, nil
}

// publishOnce hard-links src at dst (copying when links are unsupported)
// unless dst already exists — content addressing makes it identical.
func publishOnce(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("attachment-local: mkdir %s: %w", filepath.Dir(dst), err)
	}
	if err := os.Link(src, dst); err == nil || os.IsExist(err) {
		return syncDir(filepath.Dir(dst))
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("attachment-local: publish read: %w", err)
	}
	if err := os.WriteFile(dst, data, 0o444); err != nil {
		return fmt.Errorf("attachment-local: publish copy: %w", err)
	}
	return syncDir(filepath.Dir(dst))
}

// FilePath implements attachment.FileStore.
func (s *LocalStore) FilePath(ref attachment.FileAttachmentRef) (string, error) {
	path, err := s.storedFilePath(ref)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%w: %s", attachment.ErrNotFound, ref.AttachmentID)
	}
	return path, nil
}

// readerWithContext stops a long copy once ctx is done.
type readerWithContext struct {
	ctx context.Context
	r   io.Reader
}

func (rc readerWithContext) Read(p []byte) (int, error) {
	if err := rc.ctx.Err(); err != nil {
		return 0, err
	}
	return rc.r.Read(p)
}
