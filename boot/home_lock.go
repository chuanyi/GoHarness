package boot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var ErrHomeBusy = errors.New("已有 Harness 实例正在使用该数据目录")

// Keep a strong reference until process termination. Boot may leave plugin
// goroutines running even on failure. Neither a UI close callback nor a
// return from Boot is a safe point to unlock. The OS also handles os.Exit.
var owner struct {
	sync.Mutex
	file *os.File
}

// OwnHome must precede logs, client state and Boot in local manager processes.
// Remote clients and sandbox runners must not call it.
func OwnHome() error {
	owner.Lock()
	defer owner.Unlock()
	if os.Getenv("GOHARNESS_HOME") == "" {
		if _, err := os.UserHomeDir(); err != nil {
			return fmt.Errorf("无法定位用户目录，请设置 GOHARNESS_HOME: %w", err)
		}
	}
	dir, err := filepath.Abs(ResolveHome().Dir)
	if err != nil {
		return fmt.Errorf("解析 Harness 数据目录: %w", err)
	}
	if owner.file != nil {
		return fmt.Errorf("当前进程已管理 Harness 数据目录 %s", filepath.Dir(owner.file.Name()))
	}
	f, err := lockHome(dir)
	if err != nil {
		return err
	}
	if err = os.Setenv("GOHARNESS_HOME", dir); err != nil {
		_ = f.Close()
		return fmt.Errorf("设置 Harness 数据目录 %s: %w", dir, err)
	}
	owner.file = f
	return nil
}

func lockHome(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("无法创建 Harness 数据目录 %s，请检查路径及写入权限: %w", dir, err)
	}
	// Never unlink this file. All contenders must lock the same file object.
	f, err := lockFile(filepath.Join(dir, ".goharness.lock"))
	if errors.Is(err, ErrHomeBusy) {
		return nil, fmt.Errorf("%w：%s\n请先关闭已有实例，或使用其他数据目录（桌面端 -home，命令行 GOHARNESS_HOME）。", err, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("无法锁定 Harness 数据目录 %s，请检查权限和文件系统: %w", dir, err)
	}
	return f, nil
}
