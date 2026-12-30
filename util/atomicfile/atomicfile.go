// Package atomicfile writes a file by temp file + rename, so readers see
// either the old or the new content, never a torn write.
package atomicfile

import (
	"os"
	"path/filepath"
	"time"
)

// renameAttempts bounds the retry of a transiently refused rename:
// 10ms doubling to ~1.3s in total.
const renameAttempts = 8

// WriteFile writes data to path atomically. On Windows, replacing a file
// that another handle has open (a concurrent reader, an indexer or AV
// scan) fails with a sharing/access error until that handle closes, so
// the rename is retried with backoff before giving up. The temp file is
// removed on failure.
func WriteFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		if werr != nil {
			return werr
		}
		return cerr
	}
	delay := 10 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err = os.Rename(tmpName, path)
		if err == nil || attempt == renameAttempts || !transientRenameError(err) {
			break
		}
		time.Sleep(delay)
		delay *= 2
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
