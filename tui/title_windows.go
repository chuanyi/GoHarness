//go:build windows

package tuihost

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleTitleW = modKernel32.NewProc("GetConsoleTitleW")
	procSetConsoleTitleW = modKernel32.NewProc("SetConsoleTitleW")
)

// saveConsoleTitle records the console title the TUI is about to animate
// and returns a func that puts it back.
func saveConsoleTitle() (restore func()) {
	buf := make([]uint16, 1024)
	n, _, _ := procGetConsoleTitleW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return func() {}
	}
	prev := append([]uint16(nil), buf[:n]...)
	prev = append(prev, 0)
	return func() {
		_, _, _ = procSetConsoleTitleW.Call(uintptr(unsafe.Pointer(&prev[0])))
	}
}
