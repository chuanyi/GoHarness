package sessiontitle

// Title normalization (dsh session-title/normalize.ts port): terminal-safe
// one-line titles with a UTF-8 byte budget, plus the deterministic
// first-prompt fallback derivation.
//
// Moved here from host/apiproxy/session-title.go so provider titles, fallback
// titles and user renames all share one budget and one sanitizer. Two
// normalizers is guaranteed drift.

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxTitleBytes matches dsh's default session-title config (80).
const MaxTitleBytes = 80

var (
	// OSC 命令转义（含未终止尾部；RE2 无负向先行，非贪婪式等价：
	// 内容止于第一个终止符 BEL/ESC-\）。
	oscSequence = regexp.MustCompile(`(?:\x1b\]|\x9d)[^\x07]*?(?:\x07|\x1b\\|$)`)
	// CSI 控制序列（SGR 颜色等）。
	csiSequence = regexp.MustCompile(`(?:\x1b\[|\x9b)[0-?]*[ -/]*[@-~]`)
	// 其余两字节 ESC 控制序列。
	escSequence = regexp.MustCompile(`\x1b[@-_]`)
	// 非空白 C0/C1 控制字符。
	controlCharacter = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]`)
	// 方向性与不可见控制字符（可让标题显示具有欺骗性）。
	directionalControl = regexp.MustCompile(`[\x{200b}\x{200e}\x{200f}\x{202a}-\x{202e}\x{2060}-\x{2064}\x{2066}-\x{206f}\x{feff}]`)
)

// CleanTitleText removes controls and produces one trimmed,
// whitespace-normalized line (dsh cleanTitleText). Runs of any whitespace
// collapse to a single space, which is what makes FallbackTitle's
// space-splitting well defined.
func CleanTitleText(input string) string {
	input = oscSequence.ReplaceAllString(input, "")
	input = csiSequence.ReplaceAllString(input, "")
	input = escSequence.ReplaceAllString(input, "")
	input = controlCharacter.ReplaceAllString(input, "")
	input = directionalControl.ReplaceAllString(input, "")
	return strings.TrimSpace(strings.Join(strings.Fields(input), " "))
}

// TruncateUTF8 truncates to a UTF-8 byte budget without splitting a code
// point (dsh truncateTitleUtf8): it returns the LEADING bytes that fit.
func TruncateUTF8(input string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(input) <= maxBytes {
		return input
	}
	used := 0
	for used < len(input) {
		_, size := utf8.DecodeRuneInString(input[used:])
		if used+size > maxBytes {
			break
		}
		used += size
	}
	return input[:used]
}

// NormalizeTitle sanitizes one accepted title and enforces the byte budget;
// may return "" after sanitization (dsh normalizeSessionTitle).
func NormalizeTitle(input string, maxBytes int) string {
	return strings.TrimRight(TruncateUTF8(CleanTitleText(input), maxBytes), " ")
}

// FallbackTitle derives the deterministic first-prompt fallback (dsh
// fallbackSessionTitle): the leading maxWords whitespace-delimited words of
// the cleaned text, within maxBytes.
//
// Note for CJK input: there is no whitespace to split on, so the whole
// message is one "word" and the result is the leading maxBytes worth of
// characters (40 bytes ≈ 13 hanzi at the default). That is dsh's algorithm
// verbatim — the fallback only has to make sessions distinguishable; the
// actual summarization is the model revision's job.
func FallbackTitle(input string, maxWords, maxBytes int) string {
	if maxWords <= 0 {
		return ""
	}
	words := make([]string, 0, maxWords)
	for _, word := range strings.Split(CleanTitleText(input), " ") {
		if word == "" {
			continue
		}
		words = append(words, word)
		if len(words) == maxWords {
			break
		}
	}
	return strings.TrimRight(TruncateUTF8(strings.Join(words, " "), maxBytes), " ")
}
