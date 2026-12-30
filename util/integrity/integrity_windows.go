//go:build windows

package integrity

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// processRID reads the integrity RID from the process token's
// TokenIntegrityLevel (a TOKEN_MANDATORY_LABEL whose SID is S-1-16-<rid>).
func processRID() (uint32, bool) {
	tok := windows.GetCurrentProcessToken()
	var n uint32
	_ = windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 {
		return 0, false
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return 0, false
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0])).Label.Sid
	count := sid.SubAuthorityCount()
	if count == 0 {
		return 0, false
	}
	return sid.SubAuthority(uint32(count) - 1), true
}
