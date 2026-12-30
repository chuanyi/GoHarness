package workspacechanges

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // content addressing, as dsh does; not a security boundary
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// binaryProbeBytes is how many leading bytes git inspects for a NUL byte
// before treating content as binary.
const binaryProbeBytes = 8000

// captureKind classifies one captured side of a path (dsh Capture).
type captureKind int

const (
	captureAbsent    captureKind = iota // no file at the path
	captureOversized                    // a regular file larger than the cap; content not stored
	captureFile                         // a stored copy named by the SHA-1 of its bytes
)

// capture is one captured side of a path.
type capture struct {
	kind   captureKind
	file   string
	binary bool
	oid    string // Git blob ID of the raw preimage; empty for unknown content
}

// captureFileAt stores the current content of one path under dir,
// content-addressed. At most maxBytes+1 bytes are read. It returns ok=false
// for a path that is neither absent nor a regular file (dsh captureFile).
func captureFileAt(absolute, dir string, maxBytes int) (capture, bool, error) {
	f, err := os.Open(absolute)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return capture{kind: captureAbsent, oid: absentOID}, true, nil
		}
		return capture{}, false, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return capture{}, false, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return capture{}, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	_ = f.Close()
	if err != nil {
		return capture{}, false, err
	}
	if len(data) > maxBytes {
		return capture{kind: captureOversized}, true, nil
	}
	sum := sha1.Sum(data) //nolint:gosec // content addressing
	file := filepath.Join(dir, hex.EncodeToString(sum[:]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return capture{}, false, err
	}
	// Identical content across paths and turns shares one copy.
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		_, werr := out.Write(data)
		cerr := out.Close()
		if werr != nil {
			return capture{}, false, werr
		}
		if cerr != nil {
			return capture{}, false, cerr
		}
	case !errors.Is(err, fs.ErrExist):
		return capture{}, false, err
	}
	probe := data
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
	}
	return capture{kind: captureFile, file: file, oid: blobID(data), binary: bytes.IndexByte(probe, 0) >= 0}, true, nil
}

// sameCapture reports whether two captures are known to hold the same
// content; an oversized side is never known to match.
func sameCapture(a, b capture) bool {
	if a.kind == captureAbsent || b.kind == captureAbsent {
		return a.kind == b.kind
	}
	return a.kind == captureFile && b.kind == captureFile && a.file == b.file
}

func nonBlank(v any) string {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// mutationPath is the path a first-party file-tool call is about to mutate:
// `write`, `edit`, and the mutating `str_replace_editor` commands (dsh
// mutationPath). Other tools, reads, and incomplete arguments yield "".
func mutationPath(name string, args any) string {
	record, ok := args.(map[string]any)
	if !ok {
		return ""
	}
	switch name {
	case "write":
		if _, ok := record["content"].(string); ok {
			return nonBlank(record["file_path"])
		}
	case "edit":
		_, o := record["old_string"].(string)
		_, n := record["new_string"].(string)
		if o && n {
			return nonBlank(record["file_path"])
		}
	case "str_replace_editor":
		switch record["command"] {
		case "create", "str_replace", "insert":
			return nonBlank(record["path"])
		}
	}
	return ""
}
