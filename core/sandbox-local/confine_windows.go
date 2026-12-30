//go:build windows

package sandboxlocal

import (
	"os"

	"go-harness/core/sandbox"
)

// confineBackend is the Windows ACL restricted-token backend (dsh
// sandbox-windows-acl runner prefix): the runner IS this binary, invoked
// as `go-harness confine --workspace <dir> --mode <mode> -- <argv...>`.
type confineBackend struct {
	exe string
}

// newConfineBackend resolves the runner executable; nil when unavailable.
func newConfineBackend() sandbox.ConfineBackend {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return nil
	}
	return &confineBackend{exe: exe}
}

func (b *confineBackend) Available() bool { return b.exe != "" }

func (b *confineBackend) Confine(req sandbox.ConfineRequest) (sandbox.ConfineResponse, error) {
	wrapped := make([]string, 0, len(req.Argv)+6)
	wrapped = append(wrapped, b.exe, "confine",
		"--workspace", req.Workspace,
		"--mode", req.Mode,
		"--")
	wrapped = append(wrapped, req.Argv...)
	// WRITE_RESTRICTED 只交叉检查写访问（dsh 记载的部分强制执行边界：
	// Everyone 可写目标仍可写、读侧与网络不受限）。
	return sandbox.ConfineResponse{Wrapped: wrapped, Enforcement: "partial"}, nil
}
