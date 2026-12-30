package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

var longTurns = flag.Int("turns", 150, "long: conversation turns to build before measuring")

// scenarioLong (opt-in) measures responsiveness with a long transcript:
// it builds -turns turns (each a pasted markdown block the mock echoes:
// heading, wrapping paragraph, list, code fence), then times keystroke
// echo in the composer and PgUp / PgDn repaints. Rendering used to cost
// O(transcript) per frame, so these grew with the
// session; with the virtualized transcript they stay flat.
func scenarioLong(e harnessEnv) error {
	home, err := mkHome(e)
	if err != nil {
		return err
	}
	s, err := e.start(home, 120, 40)
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("long")
	if err := s.waitFor("session: web-", 30*time.Second); err != nil {
		return err
	}

	start := time.Now()
	var turnLat []time.Duration
	for i := 1; i <= *longTurns; i++ {
		lines := []string{
			fmt.Sprintf("## turn %03d", i),
			"A paragraph long enough to wrap: the parser walks every byte of the input and allocates a new slice per record, 这一段中文也要参与折行计算以覆盖宽字符的处理路径。",
			"- item one with `inline code`",
			"- item two with **bold** text",
			"```go",
			fmt.Sprintf("func f%03d() int { return %d }", i, i),
			"```",
		}
		// One write is a paste burst: Enter inserts newlines in the composer.
		if err := s.send(strings.Join(lines, "\r")); err != nil {
			return err
		}
		if err := s.waitFor(fmt.Sprintf("func f%03d()", i), 30*time.Second); err != nil {
			return fmt.Errorf("turn %d paste: %w", i, err)
		}
		time.Sleep(30 * time.Millisecond) // past the paste-burst gap
		t0 := time.Now()
		if err := s.send("\r"); err != nil {
			return err
		}
		if err := s.waitFor(fmt.Sprintf("我收到了：## turn %03d", i), 30*time.Second); err != nil {
			return fmt.Errorf("turn %d reply: %w", i, err)
		}
		turnLat = append(turnLat, time.Since(t0))
	}
	fmt.Printf("  built %d turns in %s; submit→reply on screen: first10 %s, last10 %s\n",
		*longTurns, time.Since(start).Round(time.Millisecond),
		median(turnLat[:min(10, len(turnLat))]), median(turnLat[max(0, len(turnLat)-10):]))
	if err := s.waitGone("esc to interrupt", 10*time.Second); err != nil {
		return err
	}

	// Keystroke echo: type one rune at a time, each after the previous
	// one showed up in the composer.
	var keyLat []time.Duration
	typed := "❯ "
	for _, r := range "measurekeystrokelatency" {
		typed += string(r)
		lat, err := s.timeUntil(func(scr string) bool { return strings.Contains(scr, typed) }, func() error { return s.send(string(r)) })
		if err != nil {
			return fmt.Errorf("keystroke %q: %w", r, err)
		}
		keyLat = append(keyLat, lat)
	}
	if err := s.send("\x03"); err != nil { // ctrl+c clears the composer
		return err
	}
	if err := s.waitGone(typed, 5*time.Second); err != nil {
		return err
	}

	// Scrolling: each PgUp (until the top) then as many PgDn, timed until
	// the screen changed.
	var scrollLat []time.Duration
	ups := 0
	for i := 0; i < 20; i++ {
		key := "\x1b[5~" // pgup
		if i >= 10 || strings.Contains(s.scr.Text(), "Welcome to go-harness") {
			if ups == 0 {
				break
			}
			key, ups = "\x1b[6~", ups-1 // pgdn
		} else {
			ups++
		}
		before := s.scr.Text()
		lat, err := s.timeUntil(func(scr string) bool { return scr != before }, func() error { return s.send(key) })
		if err != nil {
			return fmt.Errorf("scroll %d: %w", i, err)
		}
		scrollLat = append(scrollLat, lat)
		time.Sleep(50 * time.Millisecond) // let the frame finish (no spinner: the screen is stable)
	}

	fmt.Printf("  keystroke echo: %s\n  pgup/pgdn repaint: %s\n", stats(keyLat), stats(scrollLat))
	if m := median(keyLat); m > 100*time.Millisecond {
		return fmt.Errorf("keystroke echo median %s with %d turns, want < 100ms", m, *longTurns)
	}
	if m := median(scrollLat); m > 100*time.Millisecond {
		return fmt.Errorf("scroll repaint median %s with %d turns, want < 100ms", m, *longTurns)
	}
	return nil
}

// timeUntil runs act and returns how long until the screen satisfies ok
// (polled every 2ms).
func (s *session) timeUntil(ok func(string) bool, act func() error) (time.Duration, error) {
	t0 := time.Now()
	if err := act(); err != nil {
		return 0, err
	}
	deadline := t0.Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok(s.scr.Text()) {
			return time.Since(t0), nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return 0, fmt.Errorf("screen did not change in 10s\n%s", s.scr.Text())
}

func mkHome(e harnessEnv) (string, error) {
	return os.MkdirTemp(e.work, "home-")
}

func median(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	c := slices.Clone(d)
	slices.Sort(c)
	return c[len(c)/2].Round(time.Millisecond / 10)
}

func stats(d []time.Duration) string {
	c := slices.Clone(d)
	slices.Sort(c)
	r := func(x time.Duration) time.Duration { return x.Round(time.Millisecond / 10) }
	return fmt.Sprintf("median %s  p90 %s  max %s  (n=%d)", r(c[len(c)/2]), r(c[len(c)*9/10]), r(c[len(c)-1]), len(c))
}
