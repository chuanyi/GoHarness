# GoHarness 源码与第三方声明

GoHarness 与 gocordis 的自有代码按 [MIT](LICENSE) 提供。上游代码、数据和资源保留各自版权及许可。单独分发源码子集或二进制时请同时交付适用的许可全文、归属、修改说明和 NOTICE。

## 移植和直接随附

- [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness/tree/477b4f420553e8a52c2fbccc464d7561b239c443) 的 [MIT 原文](licenses/DeepSeek.txt) 适用于取自上游的内容。Go 实现移植了插件与会话、工具、模型、提示词、预设、协议、测试与快照，并包含本地变更。该提交是版本对照点，早期移植跨多个版本。浏览器前端不在本发行树中。
- gocordis 是 Go 服务容器实现，参考 [Cordis](https://github.com/cordiverse/cordis/tree/8cc9e33fab69e2d0476d126baaf2acb24e6a6ab4) 的语义，保留 [Shigma 的 MIT 声明](licenses/Cordis.txt)。此处没有随附 Cordis 的 JS 框架。
- [仓内依赖](internal-deps/README.md) 记录三个模块的导入提交、排除项与补丁。[MyGo](internal-deps/mygo/LICENSE) 和 [Go TUI](internal-deps/go-tui/LICENSE) 各自适用上游 MIT。MyGo 的桥接、生成器和测试输入仍属于该模块。其 internal/shader 与 internal/shaderir 改编自 Ebitengine 16f18b0，见 [Apache 2.0](internal-deps/mygo/internal/shader/LICENSE) 和文件头。保留 [loading](internal-deps/mygo/plugins/loading/NOTICE.md) 与 [permissionflow](internal-deps/mygo/plugins/permissionflow/NOTICE.md) 声明。
- MyGo Markdown 提示图标来自 [Octicons](licenses/Octicons.txt)。终端主题来自 iTerm2-Color-Schemes，版本 20260921-150923-0b55a9e，许可全文在 ghostty_themes.go。CLDR 48.2.0 与 Unihan 16.0.0 见 [Unicode](licenses/Unicode.txt)。桌面应用使用系统字体，不复制系统字体文件。
- Windows amd64 搜索嵌入 ripgrep 14.1.1，保留 [原许可](core/tool-fs-search/rgbin/LICENSE.txt) 和 [声明](core/tool-fs-search/rgbin/NOTICE.txt)。压缩载荷及嵌入它的两端程序分发时还须随附[内含组件许可](core/tool-fs-search/rgbin/THIRD_PARTY_NOTICES.txt)，含 encoding_rs 0.8.34 的 WHATWG 数据声明、PCRE2 和 Rust。[资源清单](licenses/Assets.md) 记录来源、用途和哈希。

## 构建、运行和开发

- [Go 模块版本及原文](licenses/Go.md) 根据 Windows amd64 的包依赖与 EXE 构建信息整理。另见 [Go 运行时](licenses/Go-runtime.txt)。普通外部模块通过各 go.mod 和 go.sum 获取。测试或工具依赖与实际链接清单分列。更换平台、标签或版本后须重新核算。工作流运行时使用 goja，两端分发须同时提供其模块许可及 [Lucent](licenses/go/github.com_dop251_goja@v0.0.0-20260911104922-fabc3b8078ad/ftoa/LICENSE_LUCENE)、[V8](licenses/go/github.com_dop251_goja@v0.0.0-20260911104922-fabc3b8078ad/ftoa/internal/fast/LICENSE_V8) 声明。两端还包含 klauspost/compress v1.19.2 的 [xxhash MIT 原文及 Caleb Spare 署名](licenses/go/github.com_klauspost_compress@v1.19.2/zstd/internal/xxhash/LICENSE.txt)。可选 task build-binary 应用 patches/goja-noreflectmethods.patch 到 goja 的固定副本，改动方法反射，普通构建未应用。
- [Ghostty VT](https://github.com/ghostty-org/ghostty/tree/befcdfd2c3a1cb24d9ec886e93c95b2b5daa7028) 通过 [MyGo 平台清单](internal-deps/mygo/plugins/terminal/mygo-plugin.json) 解析，见 [上游许可](licenses/Ghostty.txt)。开发时可下载校验。源码不含 DLL。Windows 便携构建从固定地址或指定文件校验后随包提供 DLL 和[终端组件声明](licenses/terminal/README.md)。保留 EXE 旁的库，避免触发开发模式下载回退。
- 本清单用于源码维护。重发第三方预编译文件前须核实其内含依赖，另行检查品牌素材和示例媒体的授权范围。
