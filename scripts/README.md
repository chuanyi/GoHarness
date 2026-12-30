# Go 开发脚本

从仓库根目录执行，设置 GOWORK=off。Windows 上使用 PowerShell 运行 ./scripts/build-portable.ps1 -OutputDirectory <新目录>，生成 CLI 和 Desktop。Linux 构建入口见 build-linux.sh。

修改 tui/view 中的 GSX 后运行 bash scripts/tui-generate.sh，检查生成的 Go 差异。终端 PTY 测试使用 bash scripts/terminal-e2e.sh。可选 CLI 补丁由 task build-binary 调用 scripts/modpatch，普通 go build 和便携构建不使用该补丁。
