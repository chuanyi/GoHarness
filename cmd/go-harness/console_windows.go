package main

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A console opened by Explorer disappears as soon as its only process exits.
func waitForConsole(out *os.File) {
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil || windows.GetConsoleMode(windows.Handle(out.Fd()), &mode) != nil {
		return
	}
	var ids [2]uint32
	list := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	n, _, _ := list.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	if n == 1 {
		_, _ = fmt.Fprintln(out, "按 Enter 键退出。")
		_, _ = fmt.Scanln()
	}
}
