//go:build !windows

package main

import "os"

func waitForConsole(*os.File) {}
