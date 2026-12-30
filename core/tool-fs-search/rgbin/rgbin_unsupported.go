//go:build !windows || !amd64

// Vendored ripgrep fallback for platforms not yet populated. When the host
// runs on Linux/darwin/any-arch other than windows/amd64, Available reports
// false and ResolvePath returns ErrUnsupported. The plugin's apply path
// catches this and surfaces the dsh verbatim message at install time (a
// fail-closed gate).
//
// To enable a new platform: download the matching triple from
// https://github.com/BurntSushi/ripgrep/releases, compress it with
// `go run ./core/tool-fs-search/rgbin/zstdpack <rg> rgbin/rg_<GOOS>_<GOARCH>[.exe].zst`,
// and add a new rgbin_<GOOS>_<ARCH>.go with the matching //go:build
// constraint + //go:embed directive.

package rgbin

// compressed is empty on platforms without a vendored build.
var compressed []byte
