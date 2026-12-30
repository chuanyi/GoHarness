// dump-session is a tiny diagnostic that reads a zstd-compressed
// JSONL session log and prints matching lines. Used to read the
// session files when no zstd binary is on PATH.
//
// Usage: dump-session <path.zst> [grep-substring]
package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: dump-session <path.zst> [grep-substring]")
		os.Exit(2)
	}
	needle := ""
	if len(os.Args) > 2 {
		needle = os.Args[2]
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer func() { _ = f.Close() }()
	zr, err := zstd.NewReader(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zstd reader:", err)
		os.Exit(1)
	}
	defer zr.Close()
	out := bufio.NewWriter(os.Stdout)
	defer func() { _ = out.Flush() }()
	if err := dump(zr, needle, out); err != nil {
		_ = out.Flush()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// dump writes every line of the decompressed log r that contains needle
// (every line when needle is empty). The session writer may wrap the zstd
// payload in a gzip stream; that layer is detected by peeking the magic
// bytes. The peek happens on a buffered reader, so every later read must
// go through that same reader — reading the underlying stream instead
// silently dropped the buffered first 4KB (the header and earliest
// events).
func dump(r io.Reader, needle string, w io.Writer) error {
	br := bufio.NewReader(r)
	var src io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("gzip reader: %w", err)
		}
		defer func() { _ = gz.Close() }()
		src = gz
	}
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		if line := sc.Text(); needle == "" || strings.Contains(line, needle) {
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	return nil
}
