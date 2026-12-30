//go:build windows

package view

import (
	"fmt"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modUser32            = windows.NewLazySystemDLL("user32.dll")
	procOpenClipboard    = modUser32.NewProc("OpenClipboard")
	procCloseClipboard   = modUser32.NewProc("CloseClipboard")
	procEmptyClipboard   = modUser32.NewProc("EmptyClipboard")
	procSetClipboardData = modUser32.NewProc("SetClipboardData")

	modKernel32      = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalAlloc  = modKernel32.NewProc("GlobalAlloc")
	procGlobalFree   = modKernel32.NewProc("GlobalFree")
	procGlobalLock   = modKernel32.NewProc("GlobalLock")
	procGlobalUnlock = modKernel32.NewProc("GlobalUnlock")
	procMoveMemory   = modKernel32.NewProc("RtlMoveMemory")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

// nativeClipboard puts text on the Windows clipboard as CF_UNICODETEXT
// (CRLF line ends, as Windows apps expect).
func nativeClipboard(text string) error {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	u16, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	// Another process may hold the clipboard for a moment.
	opened := false
	for i := 0; i < 10; i++ {
		if ok, _, _ := procOpenClipboard.Call(0); ok != 0 {
			opened = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !opened {
		return fmt.Errorf("clipboard is busy")
	}
	defer func() { _, _, _ = procCloseClipboard.Call() }()
	if ok, _, e := procEmptyClipboard.Call(); ok == 0 {
		return fmt.Errorf("EmptyClipboard: %w", e)
	}
	size := uintptr(len(u16)) * unsafe.Sizeof(u16[0])
	h, _, e := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return fmt.Errorf("GlobalAlloc: %w", e)
	}
	p, _, e := procGlobalLock.Call(h)
	if p == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("GlobalLock: %w", e)
	}
	_, _, _ = procMoveMemory.Call(p, uintptr(unsafe.Pointer(&u16[0])), size)
	_, _, _ = procGlobalUnlock.Call(h)
	if ok, _, e := procSetClipboardData.Call(cfUnicodeText, h); ok == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("SetClipboardData: %w", e)
	}
	// The clipboard owns h now.
	return nil
}
