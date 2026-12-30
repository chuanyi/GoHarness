package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/boot"
	mcpclient "go-harness/core/mcp-client"
	sandboxlocal "go-harness/core/sandbox-local"
	workspacechanges "go-harness/deliverables/workspace-changes"
	gateway "go-harness/host/typert/gateway"
	"go-harness/infra/httpserver"
	"go-harness/tui/client"
	"go-harness/util/integrity"
	"gocordis/cordis"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "confine" {
		os.Exit(sandboxlocal.RunConfine(os.Args[2:]))
	}
	flag.String("config", "", "path to cordis.desktop.yml")
	home := flag.String("home", "", "override the Harness data directory")
	resume := flag.String("resume", "", "open a saved session")
	flag.Parse()
	if *home != "" {
		if err := os.Setenv("GOHARNESS_HOME", *home); err != nil {
			failBeforeWindow(err)
		}
	}
	// Forward desktop relaunches before taking the exclusive host lock.
	configureLanguages(boot.ResolveHome().Dir)
	if !lockDesktop(boot.ResolveHome().Dir) {
		return
	}
	if err := boot.OwnHome(); err != nil {
		failBeforeWindow(err)
	}
	config, err := boot.ResolveConfig(flag.CommandLine, "cordis.desktop.yml")
	if err != nil {
		failBeforeWindow(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		failBeforeWindow(err)
	}
	a := newDesktop(cwd, *resume)
	homeDir := boot.ResolveHome().Dir
	a.readWorkbench(homeDir)
	hostDone := make(chan *cordis.Context, 1)
	mygo.App.WhenReady(func() {
		a.win = newWorkbenchWindow(filepath.Join(homeDir, "desktop-window.json"), mygo.WindowOptions{
			Title: "Go Harness", Frameless: true,
			Content: ui.View(a.view),
		})
		a.installTray()
		a.win.Show()
		go func() {
			t, changes, server, flush, err := startHost(config, hostDone)
			a.win.Update(func() {
				a.starting = false
				if err != nil {
					go startupFailure(err)
					return
				}
				a.changes, a.server = changes, server
				a.start(t, flush)
			})
		}()
	})
	mygo.App.OnSecondInstance(func(_ []string, _ string) {
		if a.win != nil && !a.closed {
			showWorkbench(a.win)
		}
	})
	mygo.App.OnBeforeQuit(func(_ *mygo.QuitEvent) { a.close() })
	runErr := mygo.App.Run()
	// Boot can finish after the window closes, before its UI callback runs.
	// Resolve the currently mounted service (it can be remounted). Disposing
	// the loader root here could write disabled flags back to the config.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ctx := <-hostDone; ctx != nil {
			if changes, ok := cordis.GetAs[*workspacechanges.Service](ctx, workspacechanges.ServiceName); ok {
				changes.Close()
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		log.Print("workspace-changes: shutdown timed out; leaving recovery to next startup")
	}
	if runErr != nil {
		log.Fatal(runErr)
	}
}

func startupFailure(err error) {
	mygo.Dialog.Error(tr("Go Harness 无法启动"), err.Error())
	mygo.App.Quit()
}

func failBeforeWindow(err error) {
	mygo.App.SetName("Go Harness")
	mygo.App.WhenReady(func() { go startupFailure(err) })
	if runErr := mygo.App.Run(); runErr != nil {
		log.Print(runErr)
	}
	os.Exit(1)
}

func startHost(source boot.Config, hostDone chan<- *cordis.Context) (client.Transport, *workspacechanges.Service, *httpserver.Server, func() error, error) {
	var ctx *cordis.Context
	defer func() { hostDone <- ctx }()
	if low, _ := integrity.BelowMedium(); low {
		return nil, nil, nil, nil, fmt.Errorf("%s", tr("进程完整性级别过低，无法可靠保存会话。请从普通目录启动 Go Harness"))
	}
	if err := startLog(); err != nil {
		return nil, nil, nil, nil, fmt.Errorf(tr("打开桌面日志: %w"), err)
	}
	config, err := source.Prepare()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ctx, ld, err := boot.BootFrom(config, source.Path)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf(tr("加载 %s: %w"), config, err)
	}
	if _, err := ctx.Provide("pluginCatalog", ld.Entries(), nil); err != nil {
		return nil, nil, nil, nil, err
	}
	if _, err := ctx.Provide("pluginConfigPath", config, nil); err != nil {
		return nil, nil, nil, nil, err
	}
	if _, err := ctx.Provide("pluginLoader", ld, nil); err != nil {
		return nil, nil, nil, nil, err
	}
	g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("%s", tr("配置未提供 typertGateway"))
	}
	gateway.RegisterTyped[struct{}](g, "mcp/inventory", func(_ *cordis.Context, _ struct{}) (any, *gateway.RpcError) {
		return mcpclient.Inventory(ctx), nil
	})
	p, _ := cordis.GetAs[interface{ FlushAll() error }](ctx, "sessionPersistence")
	changes, _ := cordis.GetAs[*workspacechanges.Service](ctx, workspacechanges.ServiceName)
	flush := func() error {
		if p != nil {
			return p.FlushAll()
		}
		return nil
	}
	server, _ := cordis.GetAs[*httpserver.Server](ctx, "webServer")
	return client.NewLocal(g, ctx), changes, server, flush, nil
}

func startLog() error {
	dir := filepath.Join(boot.ResolveHome().Dir, "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "desktop.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	log.SetOutput(f)
	return nil
}

func labelPath(path string) string {
	base := filepath.Base(path)
	if base == "." || strings.TrimSpace(base) == "" {
		return tr("本地会话")
	}
	return base
}
