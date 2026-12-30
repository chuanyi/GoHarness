//go:build !windows

package view

import "errors"

// nativeClipboard is Windows-only; elsewhere /copy relies on OSC 52.
func nativeClipboard(string) error {
	return errors.New("terminal does not support OSC 52 clipboard")
}
