// go-harness 是 harness 的 CLI 启动器：无参数进入 TUI。
//
//	go-harness demo              演示脚本对话（默认 mock 适配器，确定性）
//	go-harness chat              交互式 REPL
//	go-harness prompt "问题"     单轮提问
//	go-harness tui [-resume id | -continue]  全屏终端界面
//	go-harness tui -attach 127.0.0.1:3080  连接已运行的 serve
//	go-harness acp               ACP agent（stdio JSON-RPC，默认 -config cordis.acp.yml；见 docs/acp.md）
//
// 设置 DEEPSEEK_API_KEY（或 -real）使用真实 DeepSeek 官方端点；-mock 强制
// 使用确定性 mock 适配器。
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	loaderapi "gocordis/loader"

	acphost "go-harness/acp"
	"go-harness/boot"
	"go-harness/core/agent"
	"go-harness/core/compaction"
	sandboxlocal "go-harness/core/sandbox-local"
	"go-harness/core/session"
	approval "go-harness/interaction/user-approval"
	"go-harness/llm/llm"
	tuihost "go-harness/tui"
	"go-harness/util/crypto"
	"go-harness/util/integrity"
	"go-harness/util/losslessjson"
)

func main() {
	flag.String("config", "", "指定配置文件（默认使用程序旁的对应 YAML）")
	real := flag.Bool("real", false, "强制使用真实 DeepSeek API")
	forceMock := flag.Bool("mock", false, "强制使用 mock 适配器")
	flag.Parse()
	mode, args := splitMode(flag.Args())
	// confine 是沙箱 runner 子命令（dsh sandbox-windows-acl runner 入口）：
	// 必须在不 boot 插件树的情况下以受限令牌 spawn 目标命令。
	if mode == "confine" {
		os.Exit(sandboxlocal.RunConfine(args))
	}
	// 低完整性进程写不了 home/%TEMP%：日志、会话 checkpoint、storage
	// 全部 Access denied 却还能"正常"运行。常见原因：exe 放在 dsh ACL
	// 沙箱标过 Low 标签的工作区目录里（继承 Low 标签 → 以 Low 启动）。
	if low, rid := integrity.BelowMedium(); low {
		exe, _ := os.Executable()
		fmt.Fprintf(os.Stderr, "go-harness: 进程以低完整性级别运行（S-1-16-%d），无法写入 home 目录（日志/会话/提醒都会 Access is denied）。\n"+
			"可执行文件 %s 很可能继承了所在目录的 Low 强制标签（dsh 沙箱授权过的工作区）。\n"+
			"请把 exe 放到未被标记的目录、在工作目录里用完整路径启动它，或执行: icacls \"%s\" /setintegritylevel M\n", rid, exe, exe)
		os.Exit(1)
	}
	var opts tuihost.RunOptions
	var attach string
	if mode == "tui" {
		var ok bool
		opts, attach, ok = parseTUIFlags(args)
		if !ok {
			os.Exit(2)
		}
	}
	startupErr := os.Stderr
	if attach == "" {
		if err := boot.OwnHome(); err != nil {
			startupExit(mode, startupErr, err)
		}
	}
	// TUI 模式：日志必须在 boot 之前改写到文件，否则插件 Apply 期间的
	// slog 输出会画花全屏界面。
	if mode == "tui" {
		logHome := boot.ResolveHome().Dir
		if attach != "" {
			logHome = ""
		}
		// RedirectLogs 失败时也已把日志改到临时文件或丢弃（绝不留在控制台）；
		// 原因在退出全屏后再打印。
		logPath, closeLog, logErr := tuihost.RedirectLogs(logHome)
		defer closeLog()
		if logErr != nil {
			tuiLogWarning = fmt.Sprintf("tui: 日志文件不可用（%v），本次日志写到: %q", logErr, logPath)
		}
		if attach != "" {
			// -attach：连接已在运行的 serve，不挂载本进程的插件树。
			os.Exit(runTUIAttach(attach, opts))
		}
	}
	source, err := boot.ResolveConfig(flag.CommandLine, configName(mode))
	if err != nil {
		startupExit(mode, startupErr, err)
	}
	config, err := source.Prepare()
	if err != nil {
		startupExit(mode, startupErr, err)
	}
	if mode == "acp" {
		os.Exit(runACP(config, source.Path))
	}
	promptArg := strings.Join(args, " ")
	if promptArg == "" && mode == "prompt" {
		fmt.Fprintln(os.Stderr, "用法: go-harness prompt \"你的问题\"")
		os.Exit(2)
	}

	// 启动 boot-time 内存 profiler（per-plugin Apply 前后 ReadMemStats diff）。
	// 必须在 boot.Boot **之前**装——boot 同步 Apply 所有 plugin，错过就采不到数据。
	// 默认 always-on；sub-millisecond overhead across full cordis.yml。
	// host.bootProfile RPC 读取累积数据。
	bootProf := loaderapi.NewDefaultRecorder()
	loaderapi.SetRecorder(bootProf)
	ctx, ld, err := boot.BootFrom(config, source.Path)
	if err != nil {
		startupExit(mode, startupErr, err)
	}
	// 装载结束后打印 top-10 成本表，方便直接看日志定位大头 plugin
	// （cordis.yml 物理顺序就是 mount 顺序，与 host.bootProfile.byCost 一致）。
	defer func() {
		snap := bootProf.Snapshot()
		fmt.Fprintln(os.Stderr, "\n── boot profile (top 10 by heap delta) ──")
		for i, c := range snap.ByCost {
			if i >= 10 {
				break
			}
			fmt.Fprintf(os.Stderr, "  %-30s %+8d KB  %4d ms\n",
				c.Name, c.DeltaHeapAlloc/1024, c.DurationMs)
		}
		fmt.Fprintf(os.Stderr, "  TOTAL                          %+8d KB\n",
			snap.Total.DeltaHeapAlloc/1024)
	}()
	// 插件清单目录（dynamicCordisRunner.inventory 的数据源）：挂载完成后
	// 提供到根 ctx，网关按请求读取。
	if _, err := ctx.Provide("pluginCatalog", ld.Entries(), nil); err != nil {
		startupExit(mode, startupErr, err)
	}
	// cordis.yml 路径：pluginManager.setPluginEnabled 就地改写条目的 disabled。
	if _, err := ctx.Provide("pluginConfigPath", config, nil); err != nil {
		startupExit(mode, startupErr, err)
	}
	// 实时 loader 引用：pluginInventory.list 的 fiberPhase 数据源（cordis
	// State 是活跃状态，需要按请求现查而不是一次性快照）。
	if _, err := ctx.Provide("pluginLoader", ld, nil); err != nil {
		startupExit(mode, startupErr, err)
	}
	// 注意：不要 defer ctx.Dispose()。直接销毁根 fiber 会级联处置所有子
	// fiber，而 gocordis loader 的写回监听器会把它们误判为"插件自我禁用"，
	// 把 cordis.yml 全部条目写成 disabled: true。进程退出即清理；
	// 需要显式卸载时走 loader.Reconcile/Remount 路径。

	if mode == "tui" {
		os.Exit(runTUI(ctx, opts))
	}

	// 适配器选择：有密钥则真实端点，否则 mock（-mock / -real 强制覆盖）。
	// 模型目录与 dsh llm-deepseek 一致：默认 V41 Flash，V4 Flash / V4 Pro 保留。
	provider, model := "mock", "mock-1"
	switch {
	case *forceMock:
	case *real || os.Getenv("DEEPSEEK_API_KEY") != "":
		provider, model = "deepseek-official", "deepseek-flash"
	}
	fmt.Printf("🔌 适配器: %s (model: %s)\n", provider, model)

	// 全树会话事件跟踪（演示 stream 与工具调用）。
	if _, err := cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
		printEvent(p.Event)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "事件订阅失败: %v\n", err)
		os.Exit(1)
	}

	reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		fmt.Fprintln(os.Stderr, "agents 服务缺失")
		os.Exit(1)
	}

	switch mode {
	case "resume":
		// resume 模式不创建 agent：必须先恢复持久化会话，否则新建的同名
		// agent 会遮蔽恢复目标，并把它自己的空会话 checkpoint 覆盖掉历史
		// 日志。
		runResume(reg, ctx, args)
	case "chat":
		runChat(createCliAgent(reg, ctx, provider, model), ctx)
	case "prompt":
		runOne(createCliAgent(reg, ctx, provider, model), promptArg)
	case "serve":
		// web 服务模式（对应 `dsh web` 的常驻行为）：插件树已挂载，
		// webserver 常驻直到进程退出。
		fmt.Println("go-harness web: http://127.0.0.1:3080 (Ctrl+C 退出)")
		startDebugServer(os.Getenv("GOHARNESS_DEBUG_ADDR"))
		select {}
	default:
		runDemo(createCliAgent(reg, ctx, provider, model))
	}
}

func splitMode(args []string) (string, []string) {
	if len(args) == 0 {
		return "tui", nil
	}
	return args[0], args[1:]
}

func configName(mode string) string {
	switch mode {
	case "tui":
		return "cordis.tui.yml"
	case "acp":
		return "cordis.acp.yml"
	default:
		return "cordis.yml"
	}
}

func startupExit(mode string, out *os.File, err error) {
	_, _ = fmt.Fprintln(out, "GoHarness 无法启动：", err)
	if mode == "tui" {
		waitForConsole(out)
	}
	os.Exit(1)
}

// runACP serves the ACP agent on stdin/stdout. The real stdout is kept for
// the protocol; everything else that would print there (fmt.Print* in
// plugins, the CLI's own banners) goes to stderr, where logs already go.
func runACP(config, source string) int {
	protocolOut := os.Stdout
	os.Stdout = os.Stderr
	ctx, _, err := boot.BootFrom(config, source)
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot 失败: %v\n", err)
		return 1
	}
	srv, ok := cordis.GetAs[*acphost.Server](ctx, acphost.ServiceName)
	if !ok {
		fmt.Fprintf(os.Stderr, "acp-server 插件未装载：%s 里没有 acp-server 条目\n", config)
		return 1
	}
	if err := srv.Serve(os.Stdin, protocolOut); err != nil {
		fmt.Fprintf(os.Stderr, "acp: %v\n", err)
		return 1
	}
	return 0
}

// parseTUIFlags 解析 tui 子命令参数；attach 非空表示连接远端 serve。
func parseTUIFlags(args []string) (opts tuihost.RunOptions, attach string, ok bool) {
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	resume := fs.String("resume", "", "恢复指定会话 id")
	cont := fs.Bool("continue", false, "继续当前目录最近的会话")
	cwd := fs.String("cwd", "", "新会话工作目录（默认当前目录）")
	att := fs.String("attach", "", "连接已运行的 go-harness serve（如 127.0.0.1:3080），不在本进程挂载插件树")
	if err := fs.Parse(args); err != nil {
		return opts, "", false
	}
	return tuihost.RunOptions{ResumeID: *resume, Continue: *cont, Cwd: *cwd}, *att, true
}

// tuiLogWarning 记录 TUI 日志重定向的降级原因，退出全屏后打印。
var tuiLogWarning string

// runTUI 运行全屏终端界面（cordis.tui.yml 装载的 "tui" 插件提供 Host）。
func runTUI(ctx *cordis.Context, opts tuihost.RunOptions) int {
	host, found := cordis.GetAs[*tuihost.Host](ctx, tuihost.ServiceName)
	if !found {
		fmt.Println("tui 插件未装载：请用 -config cordis.tui.yml 启动")
		return 1
	}
	err := host.Run(opts)
	if tuiLogWarning != "" {
		fmt.Println(tuiLogWarning)
	}
	if err != nil {
		fmt.Println("tui:", err)
		return 1
	}
	return 0
}

// runTUIAttach 以 WS 传输连接远端 serve 运行终端界面。
func runTUIAttach(addr string, opts tuihost.RunOptions) int {
	host, closeConn, err := tuihost.Attach(addr)
	if err != nil {
		fmt.Println("tui:", err)
		return 1
	}
	defer closeConn()
	err = host.Run(opts)
	if tuiLogWarning != "" {
		fmt.Println(tuiLogWarning)
	}
	if err != nil {
		fmt.Println("tui:", err)
		return 1
	}
	return 0
}

// createCliAgent 为 demo/chat/prompt 模式创建一次调用的 agent。每次调用
// 生成独立会话 id（与 dsh 一致：`session-<uuid>`），checkpoint 不会覆盖
// 其他调用的持久化日志；id 打印到 stdout，供 resume 续跑。
func createCliAgent(reg *agent.AgentRegistry, ctx *cordis.Context, provider, model string) agent.Agent {
	id := newSessionID()
	cwd, _ := os.Getwd()
	a, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID:           id,
		Provider:     provider,
		Model:        model,
		SystemPrompt: "你是 go-harness 演示助手，优先使用 todo 工具管理用户的待办事项。",
		Cwd:          cwd,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建 agent 失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("🆔 会话: %s（续跑: go-harness resume %s）\n", id, id)
	return a
}

// newSessionID 生成 dsh 同款会话 id：`session-` + UUIDv4（crypto/rand）。
func newSessionID() string { return "session-" + crypto.RandomUUID() }

// runDemo 跑一段脚本化对话：加待办（工具调用）→ 查待办 → 闲聊收尾。
func runDemo(a agent.Agent) {
	fmt.Println("\n═══ demo 对话开始 ═══")
	send := func(text string) {
		fmt.Println("──────────────────────────────────────")
		if err := a.Send(newUserMessage(text)); err != nil {
			fmt.Printf("发送失败: %v\n", err)
			return
		}
		<-a.WhenIdle()
	}
	send("帮我加一个待办：写周报")
	send("现在有哪些待办？")
	send("谢谢！")
	fmt.Println("\n═══ demo 结束 ═══")
	fmt.Printf("会话日志共 %d 条事件（lossless-JSON 无损）\n", len(a.Session().Events()))
}

// runResume 从持久化日志恢复会话后继续对话（断点续跑）：
// go-harness resume <sessionId> [消息]
func runResume(reg *agent.AgentRegistry, ctx *cordis.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "用法: go-harness resume <sessionId> [消息]")
		os.Exit(2)
	}
	id := args[0]
	text := "继续"
	if len(args) > 1 {
		text = strings.Join(args[1:], " ")
	}
	fmt.Printf("♻️ 恢复会话 %s\n", id)
	a, err := reg.Resume(ctx, id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "恢复失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("📂 已加载 %d 条历史事件\n", len(a.Session().Events()))
	runOne(a, text)
}

// runOne 发送单条消息并等待回合结束。
func runOne(a agent.Agent, text string) {
	if err := a.Send(newUserMessage(text)); err != nil {
		fmt.Fprintf(os.Stderr, "发送失败: %v\n", err)
		os.Exit(1)
	}
	<-a.WhenIdle()
}

// runChat 是交互式 REPL：每行一条消息，回合结束后回到提示符。chat 模式
// 安装审批 decider（与 REPL 共享 stdin reader——回合运行期间 REPL 阻塞在
// WhenIdle，不会并发读取）。
func runChat(a agent.Agent, ctx *cordis.Context) {
	fmt.Println("交互模式：每行一条消息；/compact 压缩历史；exit/quit 退出")
	reader := bufio.NewReader(os.Stdin)
	if svc, ok := cordis.GetAs[*approval.Service](ctx, "approval"); ok {
		svc.SetDecider(newReplDecider(reader).Decide)
	}
	for {
		fmt.Print("you> ")
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == "exit" || line == "quit" {
			break
		}
		if line == "/compact" {
			runCompactCommand(ctx, a)
			continue
		}
		if err := a.Send(newUserMessage(line)); err != nil {
			fmt.Printf("发送失败: %v\n", err)
			continue
		}
		<-a.WhenIdle()
	}
}

// runCompactCommand 执行一次人工压缩（dsh command-compact 的 CLI 等价）。
func runCompactCommand(ctx *cordis.Context, a agent.Agent) {
	eng, ok := cordis.GetAs[compaction.Engine](ctx, "compaction")
	if !ok {
		fmt.Println("⚠️ compaction 服务未挂载")
		return
	}
	res, err := eng.CompactNow(a, nil, "")
	if err != nil {
		var me *compaction.ManualCompactionError
		if errors.As(err, &me) {
			fmt.Printf("⚠️ /compact: %s\n", compactFailureText(me))
			return
		}
		fmt.Printf("⚠️ /compact 失败: %v\n", err)
		return
	}
	if res == nil {
		fmt.Println("✅ 没有可压缩的历史区间。")
		return
	}
	fmt.Printf("✅ 已压缩 %d 个节点（~%d tokens）→ 1 个摘要节点\n", len(res.ShadowedSeqs), res.ShadowedTokenCount)
}

// compactFailureText maps the closed manual-failure union to human text
// (dsh command-compact expectedFailure).
func compactFailureText(me *compaction.ManualCompactionError) string {
	switch me.Code {
	case compaction.CodeBusy:
		return "压缩不可用：已有进行中的压缩，或 agent 不处于空闲状态。"
	case compaction.CodeCancelled:
		return "压缩已取消。"
	case compaction.CodeChanged:
		return "所选历史在压缩期间发生了变化。对话未变；该次尝试已记入会话日志。"
	case compaction.CodeSummary:
		return "压缩未能产出更小的摘要。对话未变；该次尝试已记入会话日志。"
	case compaction.CodeCommit:
		return "压缩未能干净收尾；部分会话历史可能已变化。请检查当前会话状态后重试。"
	case compaction.CodePersistence:
		return "压缩已完成，但会话未能持久化。"
	default:
		return me.Error()
	}
}

// replDecider 是 chat 模式的交互式审批决策器：读 stdin 一行，y/Y 批准。
type replDecider struct {
	in *bufio.Reader
	mu sync.Mutex
}

func newReplDecider(in *bufio.Reader) *replDecider {
	return &replDecider{in: in}
}

func (d *replDecider) Decide(req approval.Request) approval.Outcome {
	d.mu.Lock()
	defer d.mu.Unlock()
	args, _ := losslessjson.Marshal(req.Arguments)
	fmt.Printf("⚠️ 需要批准 %s(%s) [y/N]: ", req.ToolName, args)
	line, err := d.in.ReadString('\n')
	if err == nil && (strings.TrimSpace(line) == "y" || strings.TrimSpace(line) == "Y") {
		return approval.OutcomeAllowedOnce
	}
	return approval.OutcomeCancelled
}

func newUserMessage(text string) llm.Message {
	return llm.NewUserMessage(text)
}

// printEvent 把一条会话日志事件渲染到终端（演示流式与工具调用的可见形态）。
func printEvent(ev session.Event) {
	switch ev.Type {
	case "turn/start":
		var d struct {
			Turn int `json:"turn"`
		}
		if decode(ev, &d) {
			fmt.Printf("\n── turn %d ──\n", d.Turn)
		}
	case "user/message":
		var d llm.Message
		if decode(ev, &d) && len(d.Content) > 0 {
			fmt.Printf("🧑 %s\n", d.Content[0].Text)
		}
	case "assistant/chunk":
		var d struct {
			Chunk llm.StreamChunk `json:"chunk"`
		}
		if !decode(ev, &d) {
			return
		}
		switch d.Chunk.Type {
		case llm.ChunkBlockStart:
			switch d.Chunk.BlockType {
			case llm.BlockText:
				fmt.Print("🤖 ")
			case llm.BlockReasoning:
				// 思考内容逐 token 流式到达；块标记只打一次。
				fmt.Print("💭 ")
			}
		case llm.ChunkTextDelta:
			fmt.Print(d.Chunk.Text)
		case llm.ChunkReasoningDelta:
			fmt.Print(d.Chunk.Text)
		case llm.ChunkFinish:
			fmt.Println()
			switch d.Chunk.Reason {
			case llm.FinishToolCalls:
				fmt.Println("   ↳ 请求工具调用")
			case llm.FinishError:
				fmt.Printf("   ↳ 出错: %s\n", failureText(d.Chunk.Failure))
			}
		}
	case "tool/call":
		var d struct {
			Name      string             `json:"name"`
			Arguments losslessjson.Value `json:"arguments"`
		}
		if decode(ev, &d) {
			args, _ := losslessjson.Marshal(d.Arguments)
			fmt.Printf("🔧 %s(%s)\n", d.Name, args)
		}
	case "tool/result":
		// dsh 形状：data.message 是完整 ToolResultMessage，其 content 是
		// 单个 tool-result 块，块内嵌套 content 才是文本。
		var d struct {
			Message llm.Message `json:"message"`
		}
		if !decode(ev, &d) || len(d.Message.Content) == 0 {
			return
		}
		blk := d.Message.Content[0]
		mark := "✅"
		if blk.IsError {
			mark = "❌"
		}
		for _, inner := range blk.Content {
			for line := range strings.SplitSeq(inner.Text, "\n") {
				if line == "" {
					continue
				}
				fmt.Printf("   %s %s\n", mark, line)
			}
		}
	case "turn/end":
		// dsh TurnEndReason is the discriminated-union wire shape
		// {kind: "completed" | "aborted" | "error" | "max-tokens"}; the
		// REPL prints the kind as the terminal reason so a Stop still
		// surfaces "aborted" / "error" instead of an empty placeholder
		// from a decode mismatch.
		var d struct {
			Turn   int `json:"turn"`
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		}
		if decode(ev, &d) {
			fmt.Printf("── turn %d 结束 (%s) ──\n", d.Turn, d.Reason.Kind)
		}
	}
}

func failureText(f *llm.LlmFailure) string {
	if f == nil {
		return "unknown"
	}
	return f.Message
}

// decode 把事件数据无损解码到结构体（losslessjson → encoding/json）。
func decode(ev session.Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// startDebugServer conditionally starts a loopback-only pprof + health
// server bound to the address in the supplied env var (GOHARNESS_DEBUG_ADDR).
//
// Activation contract:
//   - Empty value: no-op (production-friendly default — zero cost)
//   - Non-loopback host: refused (same constraint as the main webserver)
//   - Loopback host: starts an independent http.Server; profiles can be
//     pulled via `go tool pprof http://127.0.0.1:6060/debug/pprof/heap`
//     and the JSON snapshot is at /health for shell monitoring.
//
// The server runs in its own goroutine and lives for the rest of the
// process; it is not gracefully shut down (serve mode is foreground
// SIGINT-only — process exit reclaims it). Failures are non-fatal —
// startup prints the error and the main serve loop continues.
//
// Mounted endpoints (all from net/http/pprof, Go standard library):
//   - GET /debug/pprof/         — index
//   - GET /debug/pprof/heap     — heap profile (inuse_space by default)
//   - GET /debug/pprof/heap?gc=1 — force GC before sampling
//   - GET /debug/pprof/allocs   — allocation profile
//   - GET /debug/pprof/goroutine?debug=2 — collapsed goroutine stacks
//   - GET /debug/pprof/cmdline  — process command line
//   - POST /debug/pprof/symbol  — symbol lookup
//   - GET /health               — JSON health + MemStats snapshot
func startDebugServer(addr string) {
	if addr == "" {
		return
	}
	// Same loopback-only constraint as infra/httpserver's webserver
	// (go-harness is a single-user local tool — non-loopback debug
	// endpoints are out of scope).
	if !isLoopbackHost(addr) {
		fmt.Fprintf(os.Stderr, "⚠️  GOHARNESS_DEBUG_ADDR=%q rejected (loopback only)\n", addr)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	// The named profiles (heap / allocs / goroutine / etc.) are served
	// by pprof.Handler(name).ServeHTTP — register each explicitly.
	mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
	mux.Handle("/debug/pprof/allocs", pprof.Handler("allocs"))
	mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
	mux.Handle("/debug/pprof/threadcreate", pprof.Handler("threadcreate"))
	mux.Handle("/debug/pprof/block", pprof.Handler("block"))
	mux.Handle("/debug/pprof/mutex", pprof.Handler("mutex"))
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"heapAllocMB":  ms.HeapAlloc / (1024 * 1024),
			"heapSysMB":    ms.HeapSys / (1024 * 1024),
			"heapInuseMB":  ms.HeapInuse / (1024 * 1024),
			"heapObjects":  ms.HeapObjects,
			"sysMB":        ms.Sys / (1024 * 1024),
			"numGoroutine": runtime.NumGoroutine(),
			"numGC":        ms.NumGC,
			"nextGCMB":     ms.NextGC / (1024 * 1024),
			"time":         time.Now().UTC().Format(time.RFC3339),
		})
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		fmt.Printf("🔬 debug server: http://%s/debug/pprof/ + /health\n", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "⚠️  debug server stopped: %v\n", err)
		}
	}()
}

// isLoopbackHost accepts "host:port" or ":port" and returns true iff
// the host (or lack thereof, meaning all interfaces) is a loopback
// address. Port-0 binds ("OS picks") are allowed.
func isLoopbackHost(addr string) bool {
	// Split host:port — tolerate both ":6060" and "127.0.0.1:6060" and
	// "[::1]:6060".
	host := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host = addr[:i]
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	switch host {
	case "", "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}
