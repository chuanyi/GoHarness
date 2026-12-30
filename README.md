# GoHarness

English · [简体中文](README.zh-CN.md)

A lightweight, native AI coding workbench with a choice of model providers. Use the MyGo desktop app or work in a full-screen terminal.

**v0.7 Preview · Windows amd64 first.** Linux, macOS and Windows ARM64 have not completed delivery validation. This repository includes the Go server and API. No browser frontend is included. Neither client requires Node.js or npm.

![GoHarness Desktop reviewing a Go function and proposing tests](docs/assets/desktop.png)

## Try it

For the unsigned Windows ZIP, [verify SHA-256](docs/building.md#verify-the-windows-zip) before extracting the entire folder. Start either executable and continue at step 2 below.

To build from source, install Go 1.27.3 and run this in PowerShell 7 from the source root. Choose a new output directory.

```powershell
./scripts/build-portable.ps1 -OutputDirectory ./build/preview
```

1. Open `GoHarness/GoHarness-Desktop.exe` inside the output folder. Or run `GoHarness/go-harness.exe` from your project in Windows Terminal. Keep the entire GoHarness folder together, including ghostty-vt.dll.
2. Choose **连接模型** in Desktop or type `/connect` in the CLI. For official DeepSeek enter your API key. For an OpenAI-compatible service enter the API base (e.g. `https://example.com/v1`), key and model ID. Trusted local endpoints can use anonymous access.
3. Save as default and ask about a project file. The optional connection test may incur charges. Close one client before using the other with the same data directory.

[First session and troubleshooting](docs/getting-started.md) · [Desktop](desktop/README.md) · [CLI shortcuts](docs/tui.md)

## Work on code

- Read and search files, inspect proposed changes in a diff, and review shell commands and tool approvals.
- Switch between projects and conversations. Resume earlier work and override the model for a session with `/model`.
- Use the Desktop terminal, run the CLI in your own terminal or connect an editor through [ACP](docs/acp.md).

![GoHarness CLI in Windows Terminal reading trim.go](docs/assets/cli.png)

Both screenshots use a synthetic Go project and a local mock provider.

## Develop and contribute

The Go core uses compiled plugins and extensible model adapters. gocordis, MyGo and Go TUI are [included](internal-deps/README.md). Other public Go modules download during the build.

[Build](docs/building.md) · [Architecture](docs/architecture.md) · [Development](docs/development.md) · [Tests](docs/testing.md) · [Contributing](CONTRIBUTING.md)

**Security** — Managed keys are stored in plaintext. Tools can modify files and run commands. Check endpoints, permissions and [reporting guidance](SECURITY.md). The embedded terminal needs an additional native library.

GoHarness builds on DeepSeek Harness. Original code is [MIT licensed](LICENSE). [Third-party notices](THIRD_PARTY_NOTICES.md) cover upstream code and assets.
