package view

import (
	"hash/fnv"
	"path/filepath"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	tui "github.com/grindlemire/go-tui"
)

// syntaxMaxBytes bounds the text syntaxLines tokenizes.
const syntaxMaxBytes = 512 * 1024

var syntax = struct {
	sync.Mutex
	cache map[uint64][][]tui.TextSpan
}{cache: map[uint64][][]tui.TextSpan{}}

// syntaxLines highlights text (one span list per line, as splitKeep
// splits it) with the lexer chroma picks for path's file name, colored
// with go-tui's palette so diffs match markdown code blocks. nil: no
// lexer for the file, or the text is too large. Rows re-render every
// frame, so results are cached by content.
func syntaxLines(path, text string) [][]tui.TextSpan {
	if text == "" || len(text) > syntaxMaxBytes {
		return nil
	}
	h := fnv.New64a()
	h.Write([]byte(filepath.Base(path)))
	h.Write([]byte{0})
	h.Write([]byte(text))
	key := h.Sum64()
	syntax.Lock()
	defer syntax.Unlock()
	if out, ok := syntax.cache[key]; ok {
		return out
	}
	out := tokenizeLines(path, text)
	if len(syntax.cache) >= 64 {
		syntax.cache = map[uint64][][]tui.TextSpan{}
	}
	syntax.cache[key] = out
	return out
}

func tokenizeLines(path, text string) [][]tui.TextSpan {
	lexer := lexers.Match(filepath.Base(path))
	if lexer == nil {
		return nil
	}
	want := splitKeep(text)
	it, err := chroma.Coalesce(lexer).Tokenise(nil, strings.Join(want, "\n")+"\n")
	if err != nil {
		return nil
	}
	lines := chroma.SplitTokensIntoLines(it.Tokens())
	if len(lines) < len(want) {
		return nil
	}
	palette := tui.DefaultPalette()
	out := make([][]tui.TextSpan, len(want))
	for i := range want {
		for _, tok := range lines[i] {
			v := strings.TrimSuffix(tok.Value, "\n")
			if v == "" {
				continue
			}
			sp := tui.TextSpan{Text: v}
			if c, ok := palette[tokenKind(tok.Type)]; ok {
				sp.Style = tui.NewStyle().Foreground(c)
			}
			out[i] = append(out[i], sp)
		}
	}
	return out
}

// tokenKind maps chroma's token taxonomy onto go-tui's palette kinds
// (One Dark roles).
func tokenKind(t chroma.TokenType) tui.TokenKind {
	switch {
	case t.InCategory(chroma.Comment):
		return tui.TokenComment
	case t.InSubCategory(chroma.LiteralString):
		return tui.TokenString
	case t.InSubCategory(chroma.LiteralNumber):
		return tui.TokenNumber
	case t == chroma.KeywordConstant, t == chroma.NameBuiltin, t == chroma.NameBuiltinPseudo:
		return tui.TokenLiteral
	case t == chroma.KeywordType, t == chroma.NameFunction, t == chroma.NameFunctionMagic, t == chroma.NameClass:
		return tui.TokenType
	case t.InCategory(chroma.Keyword):
		return tui.TokenKeyword
	case t == chroma.NameTag:
		return tui.TokenKey
	case t == chroma.NameAttribute:
		return tui.TokenNumber
	case t.InCategory(chroma.Operator):
		return tui.TokenOperator
	}
	return tui.TokenPlain
}

// codeSpans prepares one highlighted line for a diff row: tabs become two
// cells and the leading indent is cut off (returned as a cell count; the
// row renders it as a spacer), with bg painted under every span when set.
func codeSpans(spans []tui.TextSpan, bg *tui.Color) (out []tui.TextSpan, indent int) {
	leading := true
	for _, sp := range spans {
		text := strings.ReplaceAll(sp.Text, "\t", "  ")
		if leading {
			trimmed := strings.TrimLeft(text, " ")
			indent += len(text) - len(trimmed)
			text = trimmed
			if text == "" {
				continue
			}
			leading = false
		}
		st := sp.Style
		if bg != nil {
			st = st.Background(*bg)
		}
		out = append(out, tui.TextSpan{Text: text, Style: st})
	}
	return out, indent
}
