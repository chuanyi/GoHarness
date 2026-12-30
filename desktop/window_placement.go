package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"

	"github.com/egoist/mygo"
	"go-harness/util/atomicfile"
)

// WorkArea and Bounds share MyGo's screen DIP coordinates. Never persist
// the expanded frame of a maximized window or the minimized parking rect.
type windowPlacement struct {
	Normal    mygo.Rectangle `json:"normal"`
	Maximized bool           `json:"maximized"`
}

func readPlacement(path string) windowPlacement {
	var p windowPlacement
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("read desktop window: %v", err)
		}
		return windowPlacement{}
	}
	return p
}

func (p windowPlacement) save(path string) {
	data, err := json.Marshal(p)
	if err == nil {
		err = atomicfile.WriteFile(path, data)
	}
	if err != nil {
		log.Printf("save desktop window: %v", err)
	}
}

// Choose the work area with the largest intersection. With no overlap
// keep the normal size if possible, centered on the primary display.
func fitPlacement(p windowPlacement, displays []mygo.Display) (windowPlacement, int, int) {
	r := p.Normal
	// Reject corrupt coordinates before doing intersection arithmetic.
	const limit = 1 << 24
	if r.Width <= 0 || r.Height <= 0 || r.Width > limit || r.Height > limit ||
		r.X < -limit || r.X > limit || r.Y < -limit || r.Y > limit {
		p = windowPlacement{}
		r = p.Normal
	}
	var target mygo.Display
	var best int64
	for _, d := range displays {
		a := d.WorkArea
		if a.Width <= 0 || a.Height <= 0 {
			continue
		}
		w := min(a.X+a.Width, r.X+r.Width) - max(a.X, r.X)
		h := min(a.Y+a.Height, r.Y+r.Height) - max(a.Y, r.Y)
		overlap := int64(max(0, w)) * int64(max(0, h))
		if target.WorkArea.Width == 0 || overlap > best || overlap == best && d.Primary {
			target, best = d, overlap
		}
	}
	a := target.WorkArea
	if a.Width == 0 {
		a = mygo.Rectangle{Width: 980, Height: 600}
	}
	// Fractional scaling rounds the work area origin and size separately.
	if target.ScaleFactor > 1 && target.ScaleFactor != float64(int(target.ScaleFactor)) && a.Width > 4 && a.Height > 4 {
		a.X++
		a.Y++
		a.Width -= 2
		a.Height -= 2
	}
	mw, mh := min(980, a.Width), min(600, a.Height)
	if r.Width == 0 {
		r.Width, r.Height = 1240, 780
	}
	r.Width = min(a.Width, max(mw, r.Width))
	r.Height = min(a.Height, max(mh, r.Height))
	if best == 0 {
		r.X = a.X + (a.Width-r.Width)/2
		r.Y = a.Y + (a.Height-r.Height)/2
	} else {
		r.X = min(max(r.X, a.X), a.X+a.Width-r.Width)
		r.Y = min(max(r.Y, a.Y), a.Y+a.Height-r.Height)
	}
	p.Normal = r
	return p, mw, mh
}

type windowGeometry interface {
	IsMinimized() bool
	IsMaximized() bool
	Bounds() mygo.Rectangle
}

func (p *windowPlacement) observe(w windowGeometry) {
	if w.IsMinimized() {
		return
	}
	p.Maximized = w.IsMaximized()
	if !p.Maximized {
		if b := w.Bounds(); b.Width > 0 && b.Height > 0 {
			p.Normal = b
		}
	}
}

func newWorkbenchWindow(path string, opts mygo.WindowOptions) *mygo.Window {
	p, mw, mh := fitPlacement(readPlacement(path), mygo.Screen.Displays())
	r := p.Normal
	opts.X, opts.Y, opts.Width, opts.Height = r.X, r.Y, r.Width, r.Height
	opts.MinWidth, opts.MinHeight = mw, mh
	opts.Hidden, opts.Maximized = true, p.Maximized
	w := mygo.NewWindow(opts)
	// (0,0) in WindowOptions requests centering, even for a saved origin.
	if r.X == 0 && r.Y == 0 {
		w.SetBounds(r)
	}
	track := func() { p.observe(w) }
	w.OnMove(track)
	// A display change while minimized or maximized must not replace
	// the normal rectangle with the current native frame.
	pendingFit := false
	refit := func() {
		track()
		fitted, width, height := fitPlacement(p, mygo.Screen.Displays())
		w.SetMinimumSize(width, height)
		pendingFit = w.IsMinimized() || w.IsMaximized()
		if !pendingFit && fitted.Normal != p.Normal {
			w.SetBounds(fitted.Normal)
		}
	}
	off := mygo.Screen.OnDisplaysChanged(refit)
	w.OnClosed(off)
	w.OnResize(func() {
		if pendingFit {
			refit()
		} else {
			track()
		}
	})
	w.OnMaximize(track)
	w.OnClose(func(*mygo.CloseEvent) {
		track()
		p.save(path)
	})
	return w
}
