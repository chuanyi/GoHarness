# 仓内 Go 模块

根模块和 desktop 各自声明相对 replace。保留原 module 名与 v0.0.0 引用，不需要 go.work。以下版本指来源仓库的 Git 提交，本地提交未必在上游公开。

|目录|来源和导入提交|用途及保留的改动|
|---|---|---|
|gocordis|自研 [Cordis](https://github.com/cordiverse/cordis) 语义移植 848033f6ddfc7ae0304f7ea721419a098dea13e8|插件树、依赖注入、事件和配置加载。完整导入，见[原说明](gocordis/README.md)。导入后为自有实现补充 [MIT](gocordis/LICENSE)。Cordis 参考许可见 [上游原文](../licenses/Cordis.txt)。|
|mygo|[egoist/mygo](https://github.com/egoist/mygo) 本地版本 e3f081e0ae88ece6ff62454a83cb1d22c76dec72|原生窗口、输入、剪贴板、Markdown、列表定位和终端加载重试。保留 [MIT](mygo/LICENSE) 及各子目录许可和 NOTICE。|
|go-tui|[grindlemire/go-tui](https://github.com/grindlemire/go-tui) 本地版本 920e0a0c3bf51ea5318c4b324231da748c2e3ed2|CLI 布局、输入、渲染与生成器。含硬件光标、宽字符、鼠标、滚动、Markdown 缓存和布局优化。见 [MIT](go-tui/LICENSE)。|

三个模块在本仓独立维护，来源提交仅作导入基线。MyGo 排除独立网站、展示截图、examples 和 website/docs-demo。仅把 native-module 中生成器及构建测试所用的三个模块移至 internal/nativegen/fixtures，调整导入和测试路径，保留原断言。需要刷新测试输入时，在该目录运行 go run generate.go。上游文档中的示例路径请对照完整 MyGo 项目。Go TUI 在导入后修改 parse.go 和 dispatch.go，避免调试日志记录密钥输入，同步时须保留两处保护。未包含 Git 元数据、未跟踪产物及实验、上游 CI 和助手配置。MyGo 未引入工作树中的可选容器双击转发。Go TUI 排除独立编辑器扩展、文档截图 docs/images 和引用外部 SDK 的 examples/27-acp-cli。部分上游文档链接因此仅在完整项目中可用。

MyGo 的 TestQuotePaths 使用 UTF-8 字节回读 PowerShell 参数，避免系统代码页影响路径断言。

MyGo 终端另需 libghostty-vt。普通开发程序可按内嵌清单下载并校验，打包应用应提供对应原生库。源码快照未额外附带 DLL。

## 手动同步

1. 选择并记录来源提交，审查相对当前快照的补丁、许可、嵌套模块、生成文件、平台资源和 replace。不要用来源工作树直接覆盖。
2. 从指定提交导出到临时目录，沿用上述排除项。对照文件清单、Git blob 和执行位后替换对应目录，复核删除项及被忽略文件。同步更新此表。
3. 设置 GOWORK=off，在根和 desktop 分别运行 go list -deps -test ./... 和 go test ./...，在三个子模块分别测试。需要更新 GSX 时从根运行 bash scripts/tui-generate.sh。
4. 用 git archive 的独立副本构建根 ./cmd/go-harness 和 desktop 下的 .，核查 go version -m，在隔离配置下用本地 Mock 验证双端交互。按平台复核终端资源。

[Windows 产品门禁](../docs/testing.md)单独验证 MyGo 的窗口应用、界面、编辑器、Markdown 和终端等相关包。变更框架时还需在适合的环境中运行受影响的扩展测试，并记录平台限制。
