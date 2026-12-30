# Windows terminal notices

MyGo release [libghostty-vt-befcdfd2c3a1](https://github.com/egoist/mygo/releases/download/libghostty-vt-befcdfd2c3a1/libghostty-vt-windows-amd64.dll)
builds [Ghostty](https://github.com/ghostty-org/ghostty/tree/befcdfd2c3a1cb24d9ec886e93c95b2b5daa7028) for x86_64-windows-gnu, ReleaseFast.
See licenses/Ghostty.txt. SHA-256 of ghostty-vt.dll is
53e8e2dd979702e8f2c48107af19be5a76efc2e88eb7cf1097218e899665da41.

These notices cover the VT build inputs from GhosttyZig.zig, SharedDeps.addSimd and their package manifests. They do not assert that every function survived linking.

* [uucode](https://github.com/jacobsandlund/uucode/tree/9d55524551411b493cca41ca06363625d90aff1e) — [MIT](uucode.md), [Hoehrmann](licenses/LICENSE_Bjoern_Hoehrmann), [Unicode](licenses/LICENSE_unicode)
* [Highway](https://github.com/google/highway/tree/66486a10623fa0d72fe91260f96c892e41aceb06) — [Apache](Highway.txt), [BSD](Highway-BSD.txt)
* [simdutf](https://github.com/simdutf/simdutf/tree/v9.0.0) — [MIT](simdutf.txt), [modified SIMD code](simd-BSD.txt) from pkg/simdutf/vendor/simdutf.h. This header identifies 9.0.0 despite the wrapper metadata 5.2.8.
* [Wuffs](https://deps.files.ghostty.org/wuffs-7411f488fe2e2c205c3d3b3d28638b7356522930.tar.gz) — [MIT](Wuffs.txt)
* MyGo embeds the [iTerm2 color schemes](themes.txt) separately in Desktop. Individual themes remain their authors’ work.
* Build toolchain reference (minimum Zig version in Ghostty) — [Zig 0.16.0](Zig.txt), [MinGW runtime](MinGW.txt).
