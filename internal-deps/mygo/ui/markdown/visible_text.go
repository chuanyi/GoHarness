package markdown

import (
	"strings"

	"github.com/egoist/mygo/ui/markdown/parser"
)

// TextPart identifies one text element. Line is -1 for an inline
// paragraph, otherwise the zero-based first line of the code or raw block.
type TextPart struct {
	Block, Line int
	Text        string
}

// VisibleText projects the default Markdown renderer's selectable text
// without a window. It uses the same inline builder, including its link
// labels, entities, HTML styles and soft breaks. Custom blocks and inline
// objects supplied by an application are outside this projection.
func VisibleText(src string, streaming bool) []TextPart {
	d := parser.New(parser.Default)
	d.SetStreaming(streaming)
	d.Set(src)
	st := viewState{doc: d}
	st.numberNotes()
	sb := spanBuilder{d: d, th: &st.th, notes: st.noteNumber}
	var parts []TextPart
	for i := 1; i < d.Len(); i++ {
		switch d.Block(i).Kind {
		case parser.Paragraph, parser.Heading, parser.TableCell:
			if d.Block(i).Kind == parser.Paragraph && (d.LineCount(i) == 0 || imagesOnly(d.Inlines(i))) {
				continue
			}
			sb.block = i
			var b strings.Builder
			sb.plain = &b
			sb.build(&para{}, spanStyle{})
			if b.Len() > 0 {
				parts = append(parts, TextPart{i, -1, b.String()})
			}
		case parser.HTMLBlock, parser.MathBlock:
			parts = append(parts, TextPart{i, 0, strings.TrimRight(d.Lines(i), "\n")})
		case parser.CodeBlock:
			for k := 0; k < d.LineCount(i); k += chunkLines {
				var b strings.Builder
				for j := k; j < min(k+chunkLines, d.LineCount(i)); j++ {
					if j > k {
						b.WriteByte('\n')
					}
					s, _ := d.Line(i, j)
					b.WriteString(s)
				}
				parts = append(parts, TextPart{i, k, b.String()})
			}
		}
	}
	return parts
}
