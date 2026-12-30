//go:build !windows

package integrity

func processRID() (uint32, bool) { return 0, false }
