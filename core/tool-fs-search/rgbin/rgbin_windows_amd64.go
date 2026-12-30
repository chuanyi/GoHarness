//go:build windows && amd64

// Vendored ripgrep binary for Windows amd64, zstd-compressed.
// Source: https://github.com/BurntSushi/ripgrep/releases/tag/14.1.1
// License: MIT OR Unlicense (see LICENSE.txt).
// Regenerate: go run ./core/tool-fs-search/rgbin/zstdpack <rg.exe> core/tool-fs-search/rgbin/rg_windows_amd64.exe.zst

package rgbin

import _ "embed"

//go:embed rg_windows_amd64.exe.zst
var compressed []byte
