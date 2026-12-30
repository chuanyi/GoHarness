GoHarness v0.7.0-preview | Windows amd64

完整解压 GoHarness，保留两个程序、ghostty-vt.dll、四个 cordis*.yml、core 预设及全部许可文件。
双击 GoHarness-Desktop.exe，在开始页或设置中选择「连接模型」。
桌面界面默认跟随系统语言，在「系统设置」的「界面语言」中可即时切换简体中文和英文。
左键单击托盘图标可显示或隐藏主窗口。关闭窗口会隐藏到托盘，右键可新建会话或退出。
双击 go-harness.exe 进入 TUI，单独输入 /connect。建议在项目目录用 Windows Terminal
运行程序完整路径，项目以当前目录为准。可用 /model 选择模型，tui -continue 续聊。
DeepSeek 官方填 API Key，OpenAI 兼容服务填 API 基址、Key 和模型 ID。测试连接可能收费。
默认数据在 %USERPROFILE%\.go-harness，可用 GOHARNESS_HOME 指定其他目录。
.credentials.yaml 明文保存托管密钥，请保护整个目录。两端共享设置、凭证和历史。
同一目录一次只能由一个本地进程管理。切换前请先退出，勿删除锁文件。
编辑器可用 go-harness.exe acp 启动 stdio 服务。高级命令包括 tui 和 serve。
无需预启动服务。内置终端需要系统 Shell 和 ConPTY。部分工具另需 Git Bash 或项目工具链。
当前预览版未签名，其他平台未验证。请只打开可信项目，执行工具前核对路径和命令。
许可见 LICENSE、THIRD_PARTY_NOTICES.md 和 licenses 目录。

Extract the entire GoHarness folder. Keep both programs, ghostty-vt.dll, all four
cordis YAML files, core presets and notices together. No separate server is required.
Double-click GoHarness-Desktop.exe and choose Connect Model on Home or in Settings.
In Settings, use Language to switch between English, Simplified Chinese and the system default.
Closing Desktop hides it to the tray. Click the icon to toggle the window.
Right-click to start a new session or quit GoHarness.
Double-click go-harness.exe for TUI and enter /connect. For project work run its full
path from your project in Windows Terminal. Use /model or restart with tui -continue.
Use a DeepSeek API key or an OpenAI-compatible API base, key and model ID.
Connection tests may incur charges. Only approve trusted paths and commands.
Settings and history are shared in %USERPROFILE%\.go-harness or GOHARNESS_HOME.
Protect .credentials.yaml (plaintext). Exit before switching clients. One local
process owns each data directory at a time. Keep the lock file in place.
Editors can run go-harness.exe acp over stdio. Other modes include tui and serve.
The terminal uses ConPTY and a local shell. Some tools require Git Bash or project
dependencies. Unsigned preview, tested target Windows amd64 only.
See LICENSE, THIRD_PARTY_NOTICES.md and licenses/ for rights and attributions.
