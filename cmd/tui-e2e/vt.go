package main

import (
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// screen is a minimal VT emulator: enough of ECMA-48 to rebuild the
// visible grid from ConPTY output (cursor addressing, erase, wrap, wide
// runes). Styling, scroll regions and modes are ignored.
type screen struct {
	mu         sync.Mutex
	cols, rows int
	cells      [][]rune
	x, y       int
	pending    []byte
	titles     []string // OSC 0/2 window titles, in order
}

func newScreen(cols, rows int) *screen {
	s := &screen{cols: cols, rows: rows}
	s.cells = make([][]rune, rows)
	for i := range s.cells {
		s.cells[i] = blankRow(cols)
	}
	return s
}

func blankRow(n int) []rune {
	r := make([]rune, n)
	for i := range r {
		r[i] = ' '
	}
	return r
}

// Write feeds terminal output.
func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := append(s.pending, p...)
	s.pending = nil
	i := 0
	for i < len(data) {
		b := data[i]
		switch {
		case b == 0x1b:
			n, ok := s.escape(data[i:])
			if !ok {
				s.pending = append([]byte(nil), data[i:]...)
				return len(p), nil
			}
			i += n
		case b == '\r':
			s.x = 0
			i++
		case b == '\n':
			s.lineFeed()
			i++
		case b == '\b':
			if s.x > 0 {
				s.x--
			}
			i++
		case b == '\t':
			s.x = (s.x/8 + 1) * 8
			if s.x >= s.cols {
				s.x = s.cols - 1
			}
			i++
		case b < 0x20 || b == 0x7f:
			i++
		default:
			r, size := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && size <= 1 && !utf8.FullRune(data[i:]) {
				s.pending = append([]byte(nil), data[i:]...)
				return len(p), nil
			}
			s.put(r)
			i += size
		}
	}
	return len(p), nil
}

func (s *screen) lineFeed() {
	if s.y == s.rows-1 {
		copy(s.cells, s.cells[1:])
		s.cells[s.rows-1] = blankRow(s.cols)
		return
	}
	s.y++
}

func (s *screen) put(r rune) {
	w := runeWidth(r)
	if s.x+w > s.cols {
		s.x = 0
		s.lineFeed()
	}
	s.cells[s.y][s.x] = r
	if w == 2 && s.x+1 < s.cols {
		s.cells[s.y][s.x+1] = 0 // continuation
	}
	s.x += w
	if s.x > s.cols {
		s.x = s.cols
	}
}

// escape consumes one escape sequence; ok=false when incomplete.
func (s *screen) escape(d []byte) (int, bool) {
	if len(d) < 2 {
		return 0, false
	}
	switch d[1] {
	case '[':
		j := 2
		for j < len(d) && (d[j] < 0x40 || d[j] > 0x7e) {
			j++
		}
		if j >= len(d) {
			return 0, false
		}
		s.csi(string(d[2:j]), d[j])
		return j + 1, true
	case ']', 'P', '_', '^':
		// OSC / DCS / APC / PM: terminated by BEL or ST.
		for j := 2; j < len(d); j++ {
			if d[j] == 0x07 {
				s.osc(d[1], d[2:j])
				return j + 1, true
			}
			if d[j] == 0x1b && j+1 < len(d) && d[j+1] == '\\' {
				s.osc(d[1], d[2:j])
				return j + 2, true
			}
		}
		return 0, false
	case '(', ')', '*', '+':
		if len(d) < 3 {
			return 0, false
		}
		return 3, true
	default:
		return 2, true
	}
}

// osc records window-title changes (OSC 0 / OSC 2).
func (s *screen) osc(kind byte, body []byte) {
	if kind != ']' {
		return
	}
	if t, ok := strings.CutPrefix(string(body), "0;"); ok {
		s.titles = append(s.titles, t)
	} else if t, ok := strings.CutPrefix(string(body), "2;"); ok {
		s.titles = append(s.titles, t)
	}
}

// Titles returns every window title set so far.
func (s *screen) Titles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.titles...)
}

func params(p string, def int) []int {
	p = strings.TrimLeft(p, "?>=<")
	if p == "" {
		return []int{def}
	}
	parts := strings.Split(p, ";")
	out := make([]int, len(parts))
	for i, s := range parts {
		if s == "" {
			out[i] = def
			continue
		}
		if k := strings.IndexByte(s, ':'); k >= 0 {
			s = s[:k]
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			n = def
		}
		out[i] = n
	}
	return out
}

func (s *screen) clampCursor() {
	if s.x < 0 {
		s.x = 0
	}
	if s.x >= s.cols {
		s.x = s.cols - 1
	}
	if s.y < 0 {
		s.y = 0
	}
	if s.y >= s.rows {
		s.y = s.rows - 1
	}
}

func (s *screen) csi(p string, final byte) {
	switch final {
	case 'H', 'f':
		ps := params(p, 1)
		row, col := ps[0], 1
		if len(ps) > 1 {
			col = ps[1]
		}
		s.y, s.x = row-1, col-1
		s.clampCursor()
	case 'A':
		s.y -= params(p, 1)[0]
		s.clampCursor()
	case 'B':
		s.y += params(p, 1)[0]
		s.clampCursor()
	case 'C':
		s.x += params(p, 1)[0]
		s.clampCursor()
	case 'D':
		s.x -= params(p, 1)[0]
		s.clampCursor()
	case 'G', '`':
		s.x = params(p, 1)[0] - 1
		s.clampCursor()
	case 'd':
		s.y = params(p, 1)[0] - 1
		s.clampCursor()
	case 'J':
		switch params(p, 0)[0] {
		case 0:
			s.eraseLine(s.y, s.x, s.cols)
			for r := s.y + 1; r < s.rows; r++ {
				s.cells[r] = blankRow(s.cols)
			}
		case 1:
			for r := 0; r < s.y; r++ {
				s.cells[r] = blankRow(s.cols)
			}
			s.eraseLine(s.y, 0, s.x+1)
		default:
			for r := range s.cells {
				s.cells[r] = blankRow(s.cols)
			}
		}
	case 'K':
		switch params(p, 0)[0] {
		case 0:
			s.eraseLine(s.y, s.x, s.cols)
		case 1:
			s.eraseLine(s.y, 0, s.x+1)
		default:
			s.eraseLine(s.y, 0, s.cols)
		}
	case 'X':
		s.eraseLine(s.y, s.x, s.x+params(p, 1)[0])
	}
}

func (s *screen) eraseLine(row, from, to int) {
	if to > s.cols {
		to = s.cols
	}
	for c := from; c < to; c++ {
		s.cells[row][c] = ' '
	}
}

// Text returns the visible grid, one line per row, trailing spaces trimmed.
func (s *screen) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for i, row := range s.cells {
		if i > 0 {
			b.WriteByte('\n')
		}
		var line strings.Builder
		for _, r := range row {
			if r != 0 {
				line.WriteRune(r)
			}
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
	}
	return b.String()
}

// runeWidth is a compact East Asian width table (wide CJK / fullwidth /
// emoji ranges).
func runeWidth(r rune) int {
	switch {
	case r >= 0x1100 && r <= 0x115F,
		r >= 0x2E80 && r <= 0x303E,
		r >= 0x3041 && r <= 0x33FF,
		r >= 0x3400 && r <= 0x4DBF,
		r >= 0x4E00 && r <= 0x9FFF,
		r >= 0xA000 && r <= 0xA4CF,
		r >= 0xAC00 && r <= 0xD7A3,
		r >= 0xF900 && r <= 0xFAFF,
		r >= 0xFE30 && r <= 0xFE4F,
		r >= 0xFF00 && r <= 0xFF60,
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x1F300 && r <= 0x1F64F,
		r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x20000 && r <= 0x3FFFD:
		return 2
	}
	return 1
}
