package cordis

import (
	"sync"
	"testing"
)

func listenerRace(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Go(func() { <-start; fn() })
	}
	close(start)
	wg.Wait()
}

func TestListenerConcurrentRemoval(t *testing.T) {
	for _, raw := range []bool{false, true} {
		c := New()
		e := NewEmitEvent[int]("test/listener-race")
		var got string
		add := func(s string) func() {
			var off func()
			var err error
			if raw {
				off, err = c.OnRaw(e.Name(), func(...any) { got += s })
			} else {
				off, err = On(c, e, func(int) { got += s })
			}
			if err != nil {
				t.Error(err)
				return func() {}
			}
			return off
		}
		emit := func() {
			if raw {
				c.EmitRaw(e.Name())
			} else {
				Emit(c, e, 0)
			}
		}
		a := add("a")
		add("b")
		d := add("d")
		add("e")
		listenerRace(a, d, a, d, func() { add("f") }, emit)
		got = ""
		emit()
		if got != "bef" {
			t.Fatalf("raw=%t survivors %q", raw, got)
		}
		x := add("x")
		listenerRace(x, x, func() { c.Dispose() })
		got = ""
		emit()
		if got != "" {
			t.Fatalf("raw=%t after disposal %q", raw, got)
		}
	}
}

func TestListenerSnapshotReentry(t *testing.T) {
	c := New()
	defer c.Dispose()
	e := NewSerialEvent[int, int]("test/listener-nested")
	var self, other func()
	var got string
	add := func(fn func(int) (int, error)) func() {
		off, err := OnSerial(c, e, fn)
		if err != nil {
			t.Fatal(err)
		}
		return off
	}
	self = add(func(n int) (int, error) {
		got += "a"
		self()
		other()
		if v, err := Serial(c, e, n+1); v != 2 || err != nil {
			t.Fatalf("nested %v %v", v, err)
		}
		return 0, nil
	})
	other = add(func(int) (int, error) { got += "b"; return 0, nil })
	add(func(n int) (int, error) { got += "c"; return n, nil })
	add(func(int) (int, error) { t.Fatal("past stop"); return 0, nil })
	if v, err := Serial(c, e, 1); v != 1 || err != nil || got != "acbc" {
		t.Fatalf("%d %v %q", v, err, got)
	}
}

func TestListenerParallelSelfRemoval(t *testing.T) {
	c := New()
	defer c.Dispose()
	e := NewParallelEvent[int]("test/listener-parallel")
	var off func()
	calls := 0
	var err error
	off, err = OnParallel(c, e, func(int) error { calls++; off(); return nil })
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Parallel(c, e, 0); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestListenerOncePublication(t *testing.T) {
	c := New()
	defer c.Dispose()
	e := NewEmitEvent[int]("test/listener-once")
	calls := 0
	emit := func() { Emit(c, e, 0) }
	listenerRace(func() {
		if _, err := Once(c, e, func(int) { calls++ }); err != nil {
			t.Error(err)
		}
	}, emit)
	emit()
	emit()
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestListenerInFlightSnapshot(t *testing.T) {
	c := New()
	defer c.Dispose()
	e := NewEmitEvent[int]("test/listener-snapshot")
	started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if _, err := On(c, e, func(n int) {
		if n == 1 {
			close(started)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	off, err := On(c, e, func(int) { calls++ })
	if err != nil {
		t.Fatal(err)
	}
	go func() { defer close(done); Emit(c, e, 1) }()
	<-started
	off()
	close(resume)
	<-done
	Emit(c, e, 2)
	if calls != 1 {
		t.Fatal(calls)
	}
}
