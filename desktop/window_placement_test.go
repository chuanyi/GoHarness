package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo"
)

func TestFitPlacement(t *testing.T) {
	rect := func(x, y, w, h int) mygo.Rectangle { return mygo.Rectangle{X: x, Y: y, Width: w, Height: h} }
	primary := mygo.Display{Primary: true, WorkArea: rect(0, 0, 1366, 728), ScaleFactor: 1}
	left := mygo.Display{WorkArea: rect(-1600, 40, 1600, 860), ScaleFactor: 1}
	screens := []mygo.Display{left, primary}
	for _, tc := range []struct {
		name        string
		screens     []mygo.Display
		saved, want mygo.Rectangle
		minW, minH  int
	}{
		{"first", screens, mygo.Rectangle{}, rect(63, 0, 1240, 728), 980, 600},
		{"valid", screens, rect(153, 45, 1041, 637), rect(153, 45, 1041, 637), 980, 600},
		{"left taskbar", []mygo.Display{{Primary: true, WorkArea: rect(50, 0, 1870, 1080)}}, mygo.Rectangle{}, rect(365, 150, 1240, 780), 980, 600},
		{"negative secondary", screens, rect(-1500, 5, 1040, 640), rect(-1500, 40, 1040, 640), 980, 600},
		{"mostly secondary", screens, rect(-800, 400, 1040, 640), rect(-1040, 260, 1040, 640), 980, 600},
		{"unplugged", screens[1:], rect(-1500, 50, 1040, 640), rect(163, 44, 1040, 640), 980, 600},
		{"parked", screens, rect(-32000, -32000, 1040, 640), rect(163, 44, 1040, 640), 980, 600},
		{"oversize", screens, rect(1250, -400, 2000, 900), rect(0, 0, 1366, 728), 980, 600},
		{"small", screens, rect(1000, 500, 100, 100), rect(386, 128, 980, 600), 980, 600},
		{"high DPI", []mygo.Display{{Primary: true, WorkArea: rect(0, 20, 900, 500), ScaleFactor: 1.5}}, mygo.Rectangle{}, rect(1, 21, 898, 498), 898, 498},
		{"corrupt", screens, rect(math.MaxInt, 2, math.MaxInt, 600), rect(63, 0, 1240, 728), 980, 600},
		{"no display", nil, mygo.Rectangle{}, rect(0, 0, 980, 600), 980, 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, w, h := fitPlacement(windowPlacement{Normal: tc.saved}, tc.screens)
			if got.Normal != tc.want || w != tc.minW || h != tc.minH {
				t.Fatalf("got %+v min %dx%d, want %+v min %dx%d", got, w, h, tc.want, tc.minW, tc.minH)
			}
			again, _, _ := fitPlacement(got, tc.screens)
			if again != got {
				t.Fatalf("drift on restart: %+v", again)
			}
		})
	}
}

func TestWindowPlacementFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop-window.json")
	if got := readPlacement(path); got != (windowPlacement{}) {
		t.Fatal(got)
	}
	if err := os.WriteFile(path, []byte(`{"maximized":true,"normal":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readPlacement(path); got != (windowPlacement{}) {
		t.Fatal(got)
	}
	for _, maximized := range []bool{true, false} {
		want := windowPlacement{Normal: mygo.Rectangle{X: 0, Y: 0, Width: 1010, Height: 615}, Maximized: maximized}
		want.save(path)
		got, _, _ := fitPlacement(readPlacement(path), []mygo.Display{{Primary: true, WorkArea: mygo.Rectangle{Width: 1366, Height: 728}}})
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
}

type placementFrame struct {
	minimized, maximized bool
	bounds               mygo.Rectangle
}

func (f placementFrame) IsMinimized() bool      { return f.minimized }
func (f placementFrame) IsMaximized() bool      { return f.maximized }
func (f placementFrame) Bounds() mygo.Rectangle { return f.bounds }

func TestWindowPlacementTransitions(t *testing.T) {
	var p windowPlacement
	normal := mygo.Rectangle{X: 153, Y: 45, Width: 1041, Height: 637}
	parked := placementFrame{minimized: true, bounds: mygo.Rectangle{X: -32000, Y: -32000, Width: 160, Height: 28}}
	for _, step := range []struct {
		frame   placementFrame
		wantMax bool
	}{
		{placementFrame{bounds: normal}, false},
		{parked, false},
		{placementFrame{maximized: true, bounds: mygo.Rectangle{X: -8, Y: -8, Width: 1382, Height: 744}}, true},
		{parked, true},
		{placementFrame{bounds: normal}, false},
	} {
		p.observe(step.frame)
		if p.Normal != normal || p.Maximized != step.wantMax {
			t.Fatalf("after %+v got %+v", step.frame, p)
		}
	}
}
