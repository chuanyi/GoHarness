# Source assets

Hashes are SHA-256 of the committed bytes. Restore from the recorded component revision unless regenerating as described below.

* Desktop assets under desktop/assets are the GoHarness terminal mark (SVG master, sidebar variant, PNG and ICO). The sidebar SVG is embedded. Use desktop/README.md to rebuild both COFF resources from the ICO. Keep the original masters when changing raster sizes.
* [ripgrep Windows MSVC x64 release](https://github.com/BurntSushi/ripgrep/releases/tag/14.1.1) ZIP SHA-256 d0f534024c42afd6cb4d38907c25cd2b249b79bbe6cc1dbee8e3e37c2b6e25a1, rg.exe f162b54de2adfc72d78adb1dbada2dedda111ae0a5e2f6e9500f4f909664c5d2. Run the zstdpack command in rgbin/NOTICE.txt. The compressed payload is embedded and extracted on demand.
* Go TUI logos are upstream docs assets. MyGo media in audio and ui/video are decoder tests. The FLAC tests describe two stereo chirps, with related AAC and ALAC encodings. The MP3 and Vorbis tests use 440 Hz tones. The video test uses red, green and blue frames with silent audio. These fixtures come from the imported MyGo tree and are excluded from the Windows ZIP. Standalone MyGo examples and the website demos are excluded. The DMG reference is a ds_store fixture, radicals.pdf a WebKit text extraction fixture. Use the imported bytes for these and the ICU and D3 reference fixtures. See the corresponding tests and scripts/chart-scales-golden.ts. From the MyGo module run go generate ./cmd/mygo for pinyin.bin and go generate ./i18n for CLDR tables. Keep matching generator versions.
* See [component revisions](../internal-deps/README.md) and [license scope](../THIRD_PARTY_NOTICES.md).

Path | Bytes | SHA-256
---|---:|---
core/tool-fs-search/rgbin/rg_windows_amd64.exe.zst | 1816677 | 643eb6722638e1bffabac831063a0ecdb7aec19937881faf68aa93446ee61792
desktop/assets/goharness-agent-sidebar.svg | 950 | 85b41b40a5b0b53b374e643739aac4c8d44b19fb0461ca0312083cf36a656ae8
desktop/assets/goharness-agent.ico | 27302 | 458bc6c81fe77d70af1070676c1a811fffe089414c088379db5e0ce83161d6d9
desktop/assets/goharness-agent.png | 26119 | dabe5a1a1cbd1b72c2115eb46930a78ce3fcc20f8bf7f6604c616365014ac5b8
desktop/assets/goharness-agent.svg | 757 | 4743c0df0298d945d3d3e8e943cbc28773c29a6dea4138babd0fcc549d49b1ec
desktop/goharness_windows_amd64.syso | 28174 | d9ea7b204fe3af1a5fb709f2983112b643409efbc472da448c728369d7b42e24
desktop/goharness_windows_arm64.syso | 28174 | 73fa16b0570afebd99bafe0465987ea549b1ab4193eaa41b44d884f08d31bf14
internal-deps/go-tui/docs/public/go-tui-logo-light-bg.svg | 5411 | fe4e0e7ffc3fc84641414bac27b07c0997f82e3737d0acd7780a60ec97640b45
internal-deps/go-tui/docs/public/go-tui-logo.svg | 5526 | f1ab22e10f5710dfa883f1a155dd181af7b5b437e49f8eb3d3fee0e079f0ecfc
internal-deps/mygo/audio/aac/testdata/fragmented.m4a | 18007 | cfd489f605d1074f357a25ec147dd4f1bb0251dafd600c025b1dd31a0d1f3985
internal-deps/mygo/audio/aac/testdata/tone.aac | 16810 | 8f545c41c0cdf8e275636cf9a22ff4b97580480625c375541f3371c6d6d2f9ca
internal-deps/mygo/audio/aac/testdata/tone.m4a | 17353 | bdcb4d2d6cb7a29b25df4a92b17f040ef1d0f49f3182d78ae9b889a6d29ea678
internal-deps/mygo/audio/flac/testdata/fragmented.m4a | 57958 | f9d5061d87e88463342460ae5e78fd4e08ae1872efcd0194c8e06301460c9079
internal-deps/mygo/audio/flac/testdata/tone.flac | 64777 | 1aa1dcaf9d05f5d6abbeec4de8af8ece4f83c2590c47ec130189e1c55bde8213
internal-deps/mygo/audio/mp3/testdata/tone.mp3 | 4640 | fac63ac2059598a8f3abbe52f0d031a133918cd117c9f82050b992f3905f7f53
internal-deps/mygo/audio/mp4/testdata/alac.m4a | 53069 | fba52ce7ebfbfaeb50bdd97418fb4ad0dcd3255bfb860dd176a9a498d563fb13
internal-deps/mygo/audio/vorbis/testdata/tone.ogg | 4803 | 1e05de34bc9175b753e63f16aa0d23e0348eb882c99bd749d6436b170e6ca85b
internal-deps/mygo/cmd/mygo/pinyin.bin | 43722 | deacb6be921819c47d28853edf3ab35f2fb5c63a42daee0d8ff69e10cb40f9d4
internal-deps/mygo/cmd/mygo/testdata/dmg.DS_Store | 16388 | f05b6c18c7e062fa830d315b30d8254d9587af005479c784205ff3a4f1451b30
internal-deps/mygo/i18n/testdata/relative_time_icu.json.gz | 340496 | 3f9a7a34402c9e2d129770d463807ecf699e9e9261996b7bff7e2d6cbd8ebe5e
internal-deps/mygo/testdata/radicals.pdf | 17902 | 77495288ea4e27d40ffdd7225b7dcfe9337db59b7933169777e082b963669aa2
internal-deps/mygo/ui/chart/testdata/nonlinear_d3.json.gz | 28319 | 2858ec75b91ebbde92956a697356711189bd1d5185a71693e42f93dcab6fbdf6
internal-deps/mygo/ui/video/testdata/rgb.mp4 | 3052 | b69d5174515e0fe8ac84c32f8a1b4fe5eb971792f1ede1f693cdc467c9f427c9
