package spilllocal

// Cordis-free storage mechanics for the local spill backend (dsh
// spill-local/store.ts port): private session-scoped directory selection,
// traversal-safe name encoding, and the exclusive owner-only write.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
)

// privateRoot is the lazy per-process default spill root: an unpredictable
// 0700-able directory under the OS temp dir (dsh privateRoot — predictable
// world-readable paths would let other local users read spilled tool output
// or plant symlinks).
var (
	privateRootMu  sync.Mutex
	privateRootDir string
)

// PrivateRoot returns the lazily created default spill root.
func PrivateRoot() string {
	privateRootMu.Lock()
	defer privateRootMu.Unlock()
	if privateRootDir == "" {
		dir, err := os.MkdirTemp("", "goharness-spill-")
		if err != nil {
			// 退化为进程临时目录下的固定前缀（创建失败极罕见）。
			dir = filepath.Join(os.TempDir(), "goharness-spill-default")
			_ = os.MkdirAll(dir, 0o700)
		}
		privateRootDir = dir
	}
	return privateRootDir
}

// encodeSegment encodes an arbitrary string as one safe path segment,
// injectively (dsh encodeSegment): each code unit kept literal when in
// [A-Za-z0-9._-] (minus ~), else escaped as ~XXXX (UTF-16 code unit). The
// whole-segment tokens "." and ".." are escaped so they can never traverse;
// an empty string encodes to "~".
func encodeSegment(raw string) string {
	if raw == "" {
		return "~"
	}
	if raw == "." {
		return "~002E"
	}
	if raw == ".." {
		return "~002E~002E"
	}
	var b strings.Builder
	for _, code := range utf16.Encode([]rune(raw)) {
		ch := string(rune(code))
		if ch != "~" && strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-", rune(code)) {
			b.WriteString(ch)
		} else {
			fmt.Fprintf(&b, "~%04X", code)
		}
	}
	return b.String()
}

// sessionDir returns the session-scoped directory: <root>/session-<hash12>
// (dsh sessionDir — short stable sha256 prefix of the session id).
func sessionDir(root, sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(root, "session-"+hex.EncodeToString(sum[:])[:12])
}

// saveTextFile writes content to a fresh file under the session-scoped
// directory and returns its path + UTF-8 byte length (dsh saveTextFile).
// The filename is a random hex prefix plus the sanitized suggested name —
// unpredictable (defeats symlink planting) yet readable. The open is
// exclusive (O_EXCL) so a pre-planted target cannot redirect the write.
func saveTextFile(root, sessionID, suggestedName, content string) (string, int, error) {
	dir := sessionDir(root, sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	var randBytes [6]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return "", 0, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%s", hex.EncodeToString(randBytes[:]), encodeSegment(suggestedName)))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	bytes := len(content)
	if _, werr := f.WriteString(content); werr != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", 0, werr
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(path)
		return "", 0, cerr
	}
	return path, bytes, nil
}
