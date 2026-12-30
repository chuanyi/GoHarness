# GoHarness

English · [简体中文](README.zh-CN.md)

**GoHarness is a Go port of DeepSeek Harness.** It maps the Cordis plugin framework and the core architecture of DeepSeek Harness 1:1 into Go. Two pure Go clients share the same Harness Core.

- **[GoHarness Desktop](desktop/README.md)** takes its cues from Codex. Switch projects, review diffs and run tests in the integrated terminal from a native MyGo interface.
- **[GoHarness TUI](docs/tui.md)** brings a Claude Code-inspired workflow to your terminal. Start in a project directory, then use the keyboard and slash commands to switch models, approve tools and resume sessions.

**[Download v0.7 Preview](https://github.com/chuanyi/GoHarness/releases/tag/v0.7.0-preview)** · Windows amd64 · [Quick start](#try-it) · [Architecture](docs/architecture.md)

![GoHarness Desktop reviewing a Go function and proposing tests](docs/assets/desktop.png)

## Why GoHarness?

- **Composable plugins.** [gocordis](internal-deps/gocordis) manages dependency injection, events and plugin lifecycles. [cordis.yml](cordis.yml) selects and connects model, tool and session services. To add a new Go plugin, register it and rebuild.
- **The full agent workflow in either client.** Start with `/plan`, delegate work to subagents and extend the toolset with skills and MCP. Context compaction keeps long sessions going. Quit one client and resume the same session in the other.
- **Low memory use and one binary per client.** Each executable bundles the core and its plugins. Local sessions run the UI and host in one process, without a separate server, browser or Node.js runtime. The Windows ZIP includes both executables and the `ghostty-vt.dll` library required by the Desktop terminal.

The [1:1 mapping](docs/migration.md) covers plugin boundaries, service interfaces and event contracts. See the [plugin port manifest](docs/plugin-port-manifest.md) for details. This repository includes the Go server and API and omits the upstream browser frontend. Delivery validation is still pending for Linux, macOS and Windows ARM64.

## Try it

For the unsigned Windows ZIP, [verify SHA-256](docs/building.md#verify-the-windows-zip) before extracting the entire folder. Start either executable and continue at step 2 below.

To build from source, install Go 1.27.3 and run this in PowerShell 7 from the source root. Choose a new output directory.

```powershell
./scripts/build-portable.ps1 -OutputDirectory ./build/preview
```

1. Open `GoHarness/GoHarness-Desktop.exe` inside the output folder. Or run `GoHarness/go-harness.exe` from your project in Windows Terminal. Keep the entire GoHarness folder together, including ghostty-vt.dll.
2. Choose **Connect model** (连接模型) in Desktop or type `/connect` in the TUI. For official DeepSeek enter your API key. For an OpenAI-compatible service enter the API base (e.g. `https://example.com/v1`), key and model ID. Trusted local endpoints can use anonymous access.
3. Save as default and ask about a project file. The optional connection test may incur charges. Quit one client before using the other with the same data directory. In Desktop builds with a tray icon, closing the window hides it. Choose **Quit GoHarness** from the tray to exit.

[First session and troubleshooting](docs/getting-started.md) · [Desktop](desktop/README.md) · [CLI shortcuts](docs/tui.md)

## Work on code

- Read and search files, inspect proposed changes in a diff, and review shell commands and tool approvals.
- Switch between projects and conversations. Resume earlier work and override the model for a session with `/model`.
- Use the Desktop terminal, run the CLI in your own terminal or connect an editor through [ACP](docs/acp.md).

![GoHarness CLI in Windows Terminal reading trim.go](docs/assets/cli.png)

Both screenshots use a synthetic Go project and a local mock provider.

## Develop and contribute

gocordis, MyGo and Go TUI are [included](internal-deps/README.md). Other public Go modules download during the build.

[Build](docs/building.md) · [Architecture](docs/architecture.md) · [Development](docs/development.md) · [Tests](docs/testing.md) · [Contributing](CONTRIBUTING.md)

**Security** — Managed keys are stored in plaintext. Tools can modify files and run commands. Check endpoints, permissions and [reporting guidance](SECURITY.md).

Original code is [MIT licensed](LICENSE). [Third-party notices](THIRD_PARTY_NOTICES.md) cover upstream code and assets.
