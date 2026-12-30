// Package rgbin carries the vendored ripgrep binary, zstd-compressed (the
// raw release binary would add ~5 MiB to go-harness.exe; compressed it is
// about a third of that). The per-platform files set `compressed`; the
// caller extracts it once per process via Extract.
package rgbin

import (
	"bytes"
	"io"

	"github.com/klauspost/compress/zstd"
)

// Available reports whether this platform has a vendored ripgrep binary.
func Available() bool { return len(compressed) > 0 }

// Extract decompresses the vendored binary into w. Callers check Available
// first; on an unvendored platform Extract writes nothing.
func Extract(w io.Writer) error {
	if !Available() {
		return nil
	}
	dec, err := zstd.NewReader(bytes.NewReader(compressed), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer dec.Close()
	_, err = io.Copy(w, dec)
	return err
}
