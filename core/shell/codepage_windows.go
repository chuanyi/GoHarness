//go:build windows

package shell

import (
	"unicode/utf8"

	"golang.org/x/sys/windows"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

// kernel32.GetConsoleOutputCP / GetOEMCP / GetACP — declared locally
// to keep this file self-contained (avoids dragging in the syscall
// package's full surface).
//
// Why we prefer GetACP() (ANSI code page) over GetConsoleOutputCP():
//
//   - GetConsoleOutputCP() reports the active console output
//     codepage. cmd.exe honors this when its `chcp` is changed.
//   - But Windows PE console utilities (`where.exe`, `taskkill.exe`,
//     `systeminfo.exe`, `sc.exe`, `net.exe`, …) write their text via
//     MUI resource strings keyed by LANGID. Those strings are encoded
//     in the system ANSI code page (GetACP) and are NOT affected by
//     `chcp`. So even on a console whose GetConsoleOutputCP returns
//     65001, a Chinese `where.exe still writes GBK bytes — exactly
//     the "garbled ��Ϣ" symptom from session c01c50f4 L1238.
//   - GetOEMCP is the install-time OEM codepage (also typically GBK
//     on Chinese Windows) and is what the Win32 console API uses for
//     `WriteConsoleA`. We prefer ACP because that's what MUI strings
//     use; OEMCP and ACP are usually equal for the locales we care
//     about but ACP is the more accurate tie-breaker.
//
// Reference: Win32NLS / MUI authoring: every string in a PE's MUI
// resource is tagged with a langID; the runtime picks the best match
// and decodes via the active CP for that language, which on Chinese
// Windows is GBK.
var (
	modKernel32  = windows.NewLazySystemDLL("kernel32.dll")
	procGetOEMCP = modKernel32.NewProc("GetOEMCP")
	procGetACP   = modKernel32.NewProc("GetACP")
)

func getOEMCP() uint32 {
	r1, _, _ := procGetOEMCP.Call()
	return uint32(r1)
}

func getACP() uint32 {
	r1, _, _ := procGetACP.Call()
	return uint32(r1)
}

// encodingForCP maps a Windows code-page identifier to its
// golang.org/x/text encoding. Returns nil for unknown / unsupported
// pages — caller then falls back to bytes-as-UTF-8. The CP list covers
// the OEM-codepage families that bash invoking Windows PE builtins on
// a non-English Windows is known to produce; extend as new locales
// surface in the field.
func encodingForCP(cp uint32) encoding.Encoding {
	switch cp {
	case 936: // GBK (Chinese Simplified)
		return simplifiedchinese.GBK
	case 950: // Big5 (Chinese Traditional)
		return traditionalchinese.Big5
	case 932: // Shift_JIS (Japanese)
		return japanese.ShiftJIS
	case 949: // EUC-KR (Korean)
		return korean.EUCKR
	}
	return nil
}

// ConsoleDecodeFunc returns a byte→string decoder suitable for
// OutputCollector that prefers UTF-8 but transparently falls back to
// the active Windows ANSI/OEM codepage when bytes are not valid UTF-8.
// This rescues bash → Windows PE builtin output (`where.exe`,
// `taskkill.exe`, `systeminfo.exe`, etc.) on non-English Windows where
// `chcp 65001` cannot propagate to the PE child (the chcp only sets
// cmd.exe's codepage; PE builtins read their text from MUI resources
// keyed by the system ANSI code page).
//
// Detection strategy:
//  1. If GetACP() == 65001 AND GetOEMCP() == 65001 → both legacy
//     channels are UTF-8 → return nil (no fallback needed; modern
//     Windows default).
//  2. Otherwise, prefer GetACP() — that's what MUI strings decode
//     through, regardless of the active console CP. If GetACP()
//     maps to a supported encoding, install the fallback.
//
// Returns nil when no fallback is needed (codepage is UTF-8 itself or
// unmapped) — caller can use bytes-as-UTF-8 directly.
func ConsoleDecodeFunc() func([]byte) string {
	acp := getACP()
	oemcp := getOEMCP()
	if acp == 65001 && oemcp == 65001 {
		// Modern Windows default — no fallback.
		return nil
	}
	// Prefer ACP (MUI-driven text); fall back to OEMCP if ACP is
	// unmapped (rare but possible on legacy installs).
	cp := acp
	if encodingForCP(cp) == nil {
		cp = oemcp
	}
	enc := encodingForCP(cp)
	if enc == nil {
		return nil
	}
	// Cache the decoder once; cheap to call repeatedly.
	dec := enc.NewDecoder()
	return func(b []byte) string {
		if utf8.Valid(b) {
			return string(b)
		}
		out, _, err := transform.String(dec, string(b))
		if err != nil {
			// Last-ditch: lossy as-UTF-8 so we never return garbled
			// Latin-1-mojibake; matches the contract "decode must
			// not crash, must always return a string".
			return string(b)
		}
		return out
	}
}
