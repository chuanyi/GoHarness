# Your first GoHarness session / 首次使用

Use Windows amd64 and a small project you trust. [Build a local preview](building.md) if you do not already have a portable folder. Keep the GoHarness folder intact when extracting or moving it.

```text
GoHarness/
  GoHarness-Desktop.exe
  go-harness.exe
  ghostty-vt.dll
  cordis.yml
  cordis.desktop.yml
  cordis.tui.yml
  cordis.acp.yml
  core/agent-presets/presets/standard/
  README.txt
  LICENSE
  THIRD_PARTY_NOTICES.md
  licenses/
```

## Start and connect / 启动和连接

Desktop follows the system language by default. Open **Settings → Language** (系统设置 → 界面语言) to switch between English and Simplified Chinese without restarting.

1. Open `GoHarness/GoHarness-Desktop.exe` and choose **Connect model** (连接模型) on the start page, in the model menu or in settings. Or open Windows Terminal in your project, run the full path to `GoHarness/go-harness.exe` without arguments, then enter `/connect` alone. Both can open without a key.
2. For official DeepSeek, enter your API key in the masked field. For an OpenAI-compatible endpoint supply its API base (e.g. `https://example.com/v1`), key and exact model ID. Omit `/chat/completions`. Choose 免认证 (Ctrl+N on the CLI key screen) only for a trusted server that accepts anonymous requests.
3. **测试连接** sends a short request that may cost money. You can go straight to **保存并设为默认**. Check replacement prompts before overwriting a saved key.
4. Open your project and try “Read trim.go and suggest three edge cases. Leave the files unchanged.” Check the paths and commands before approving tools. Review proposed edits and run your own tests.

中文速查：完整解压，保留整个 GoHarness 目录。双击桌面程序，开始页点「连接模型」，或在项目目录用 Windows Terminal 启动 CLI，单独输入 `/connect`。DeepSeek 官方只需 Key，兼容服务填 API 基址、Key 和模型 ID。可信本地服务可选免认证。测试连接可选且可能收费，点「保存并设为默认」后再发消息。不要把密钥写入提示词。统一包已包含桌面终端的 ghostty-vt.dll，见[构建说明](building.md)。

## Sessions and storage / 会话与数据

Desktop, local TUI, ACP, serve and other local commands share the user’s `.go-harness` folder. Only one process may manage it at once. Exit before switching clients. If Desktop is running in the system tray, right-click its icon and choose **Quit GoHarness**. Closing the window only hides it while the tray is available. To run concurrently set a different `GOHARNESS_HOME` per process (Desktop also accepts `-home`). Separate homes have separate settings, credentials and history. Leave `.goharness.lock` in place. A remote `tui -attach` uses the running server. Configure the model on that host.

共享默认只影响跟随默认的会话。历史会话如已固定模型，仍沿用原选择。桌面输入区的模型菜单或 CLI `/model` 可恢复共享默认。CLI 选择模型会固定当前会话并尝试更新默认。用 `go-harness tui -continue` 续聊当前项目最近的会话，或用 `go-harness tui -resume <id>` 指定历史会话。

The CLI `/model` picker pins a session and attempts to update the shared default. Existing overrides survive changes to that default. Choose 恢复使用共享默认 to follow it again.

Desktop loads `cordis.desktop.yml`. The CLI loads `cordis.tui.yml` for no arguments or `tui`, `cordis.acp.yml` for `acp`, and `cordis.yml` for `serve`, `demo`, `chat`, `prompt` and `resume`.

## Troubleshooting / 排查

- **Missing configuration** — restore the matching YAML and presets. Priority is `-config`, `GOHARNESS_CONFIG`, then the mode’s YAML beside the executable. Relative explicit paths start at the launch directory. The app does not search parent projects. Bundled settings use writable `profiles` copies under the data directory. Moving the program or changing bundled config can select a new copy. Explicit YAML can be modified in place.
- **认证失败或密钥只读** — 同名凭证从高到低为进程环境（如 `DEEPSEEK_API_KEY`）、数据目录的 `.credentials.yaml`（**明文**）、启动目录的 `.env`、数据目录的 `.env`。修改环境后重启。确认地址属于预期服务，再轮换失效密钥。Environment values override the plaintext managed store, then launch-directory and data-directory dotenv files.
- **404 / unknown model** — check the API prefix, protocol and exact model ID. For connection errors check local server status and proxy settings. Before resending, check history for completed tool actions. Ctrl+G opens CLI setup while keeping your draft.
- **目录占用或界面异常** — 先关闭占用进程。终端显示控制字符时使用支持 VT 的 Windows Terminal。分享诊断前按[安全说明](../SECURITY.md)脱敏。
