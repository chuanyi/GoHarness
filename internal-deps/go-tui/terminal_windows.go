//go:build windows

package tui

import "golang.org/x/sys/windows"

// rawModeState stores the original console mode for restoration.
type rawModeState struct {
	fd   windows.Handle
	mode uint32
}

// enableRawMode puts the Windows console into raw-ish mode and returns the
// previous mode for restoration.
func enableRawMode(fd int) (*rawModeState, error) {
	h := windows.Handle(fd)

	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}

	raw := mode
	// Strip cooked-mode flags and VT input (we read INPUT_RECORDs directly, so
	// we don't want the console pre-translating keys into escape byte streams).
	// Keep ENABLE_QUICK_EDIT_MODE on by default for native text selection and
	// right-click copy. ENABLE_MOUSE_INPUT is off by default; it is enabled
	// later via setWindowsMouseInput only when the app requests mouse reporting,
	// because it conflicts with both quick-edit and (on ConPTY-based terminals)
	// the terminal emulator's own text selection.
	raw &^= windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT | windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	raw |= windows.ENABLE_EXTENDED_FLAGS | windows.ENABLE_WINDOW_INPUT

	if err := windows.SetConsoleMode(h, raw); err != nil {
		return nil, err
	}

	return &rawModeState{fd: h, mode: mode}, nil
}

// disableRawMode restores the console to its previous mode.
func disableRawMode(state *rawModeState) error {
	if state == nil {
		return nil
	}
	return windows.SetConsoleMode(state.fd, state.mode)
}

// setWindowsMouseInput toggles ENABLE_MOUSE_INPUT and ENABLE_QUICK_EDIT_MODE on
// the console input handle. When mouse reporting is on we enable mouse input
// records and disable quick-edit (they conflict: quick-edit consumes mouse clicks
// for text selection instead of delivering them as records). When mouse reporting
// is off we restore quick-edit for native text selection and right-click copy.
func setWindowsMouseInput(fd uintptr, on bool) {
	h := windows.Handle(fd)
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return
	}
	if on {
		mode |= windows.ENABLE_MOUSE_INPUT
		mode &^= windows.ENABLE_QUICK_EDIT_MODE
	} else {
		mode &^= windows.ENABLE_MOUSE_INPUT
		mode |= windows.ENABLE_QUICK_EDIT_MODE
	}
	windows.SetConsoleMode(h, mode)
}

// getTerminalSize returns the terminal dimensions.
func getTerminalSize(fd int) (width, height int, err error) {
	h := windows.Handle(fd)
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(h, &info); err != nil {
		return 0, 0, err
	}

	width = int(info.Window.Right - info.Window.Left + 1)
	height = int(info.Window.Bottom - info.Window.Top + 1)
	return width, height, nil
}
