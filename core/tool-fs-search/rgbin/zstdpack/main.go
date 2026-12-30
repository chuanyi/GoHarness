// Command zstdpack compresses a downloaded ripgrep release binary into the
// .zst blob that rgbin embeds:
//
//	go run ./core/tool-fs-search/rgbin/zstdpack <rg.exe> core/tool-fs-search/rgbin/rg_windows_amd64.exe.zst
//
// Best-compression level, single frame, default window: the runtime decoder
// in rgbin.Extract needs no extra options.
package main

import (
	"fmt"
	"os"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: zstdpack <input> <output.zst>")
		os.Exit(2)
	}
	if err := pack(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "zstdpack:", err)
		os.Exit(1)
	}
}

func pack(in, out string) error {
	src, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return err
	}
	dst := enc.EncodeAll(src, nil)
	if err := enc.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(out, dst, 0o644); err != nil {
		return err
	}
	fmt.Printf("%s: %d -> %d bytes (%.1f%%)\n", out, len(src), len(dst), 100*float64(len(dst))/float64(len(src)))
	return nil
}
