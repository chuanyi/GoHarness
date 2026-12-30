# GoHarness

[English](README.md) · 简体中文

**GoHarness 是 DeepSeek Harness 的 Go 移植版。** 它将 Cordis 插件框架与 DeepSeek Harness 的核心架构按 1:1 移植到 Go，并在同一套 Harness Core 上提供两个纯 Go 客户端。

- **[GoHarness Desktop](desktop/README.md)** 参照 Codex 的桌面交互，用 MyGo 构建原生界面。你可以在项目间切换、审阅代码差异，并在内置终端运行测试。
- **[GoHarness TUI](docs/tui.md)** 参照 Claude Code 的终端交互。在项目目录启动，用键盘和斜杠命令切换模型、审批工具调用、继续上次的会话。

**[下载 v0.7 Preview](https://github.com/chuanyi/GoHarness/releases/tag/v0.7.0-preview)** · Windows amd64 · [快速开始](#快速开始) · [架构](docs/architecture.md)

![GoHarness Desktop 阅读 Go 函数并给出测试建议](docs/assets/desktop.png)

## 为什么用 GoHarness

- **插件可组合。** [gocordis](internal-deps/gocordis) 管理依赖注入、事件和插件生命周期。[cordis.yml](cordis.yml) 决定如何组合模型、工具和会话服务。新增 Go 插件时，注册后重新编译即可。
- **两端共用完整的智能体工作流。** 用 `/plan` 制订方案，让子智能体分担任务，通过 Skills 和 MCP 扩展工具。长会话支持上下文压缩和历史恢复。退出一端后，可以在另一端继续同一会话。
- **低内存占用，单端单二进制。** 每个客户端都把内核和插件编进自己的可执行文件。本地运行时，界面和内核在同一进程内通信，无需另启服务、浏览器或 Node.js。Windows 便携包同时提供两个 EXE，桌面内置终端另需随包提供的 `ghostty-vt.dll`。

这里的 [1:1 移植](docs/migration.md) 指插件划分、服务接口和事件契约。可查阅[插件对照表](docs/plugin-port-manifest.md)。仓库包含 Go 服务端和 API，未随附上游浏览器前端。Linux、macOS 和 Windows ARM64 尚未完成交付验证。

## 快速开始

Windows 预览包未签名。请先[核对 ZIP 的 SHA-256](docs/building.md#verify-the-windows-zip)，完整解压后双击任一 EXE，再从下方第 2 步开始。

从源码构建时，安装 Go 1.27.3 后，在源码根目录用 PowerShell 7 执行下列命令。输出目录须尚未创建。

```powershell
./scripts/build-portable.ps1 -OutputDirectory ./build/preview
```

1. 在生成目录中双击 `GoHarness/GoHarness-Desktop.exe`，或在项目目录用 Windows Terminal 运行 `GoHarness/go-harness.exe`。请保留整个 GoHarness 目录，包括 ghostty-vt.dll。
2. 桌面开始页点「连接模型」，TUI 中输入 `/connect`。DeepSeek 官方只填 API Key。OpenAI 兼容服务填 API 基址（如 `https://example.com/v1`）、Key 和模型 ID。可信的本地服务可选免认证。
3. 点「保存并设为默认」，试着询问项目中的一个文件。「测试连接」可选且可能收费。双端共享数据目录，切换前先退出另一端。桌面版显示托盘图标时，关闭窗口只会隐藏它，请右键托盘图标选择「退出 GoHarness」。

[首次使用与排错](docs/getting-started.md) · [桌面操作](desktop/README.md) · [终端快捷键](docs/tui.md)

## 编程工作流

- 阅读和搜索文件，修改代码，在 Diff 中审阅变更，核对 Shell 命令和工具审批。
- 切换项目和会话，恢复历史工作，用 `/model` 为当前会话指定模型。
- 使用桌面内置终端、独立 CLI，或通过 [ACP](docs/acp.md) 接入编辑器。

![Windows Terminal 中的 GoHarness CLI 读取 trim.go](docs/assets/cli.png)

两张截图均来自真实 Windows 程序，使用合成 Go 项目和本地模拟模型。

## 开发和贡献

[仓内提供](internal-deps/README.md) gocordis、MyGo 和 Go TUI。构建时还需获取普通公开 Go 模块。

[源码构建](docs/building.md) · [架构](docs/architecture.md) · [开发指南](docs/development.md) · [测试](docs/testing.md) · [贡献](CONTRIBUTING.md)

**安全提示**　托管密钥以明文保存。工具可以修改文件和执行命令，请核对服务地址、权限和[安全报告说明](SECURITY.md)。

自有代码采用 [MIT](LICENSE)，上游代码和资源保留[原许可及声明](THIRD_PARTY_NOTICES.md)。
