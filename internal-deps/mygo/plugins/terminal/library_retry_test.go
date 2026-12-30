package terminal

import (
	"errors"
	"sync"
	"testing"
)

func TestLibraryRetry(t *testing.T) {
	for _, binding := range []error{nil, errors.New("ABI")} {
		var l libraryLoader
		finds, binds := 0, 0
		offline := errors.New("offline")
		find := func() (string, error) {
			finds++
			if finds == 1 {
				return "", offline
			}
			return "cached", nil
		}
		bind := func(string) error { binds++; return binding }
		if l.load(find, bind) != offline {
			t.Fatal("missing failure")
		}
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				if l.load(find, bind) != binding {
					t.Error("wrong result")
				}
			})
		}
		wg.Wait()
		if finds != 2 || binds != 1 {
			t.Fatal(finds, binds)
		}
	}
}
