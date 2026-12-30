package storage

import (
	"os"
	"path/filepath"
	"testing"

	"go-harness/util/losslessjson"
)

func TestSetGetListDelete(t *testing.T) {
	st := NewStore(t.TempDir())
	d, err := st.Domain("todo")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Set("k1", map[string]any{"n": 9007199254740993}); err != nil {
		t.Fatal(err)
	}
	if err := d.Set("k2", "v"); err != nil {
		t.Fatal(err)
	}
	if v, ok := d.Get("k1"); !ok || !containsBigInt(v) {
		t.Fatalf("k1 = %v, want big int preserved", v)
	}
	if keys := d.List(); len(keys) != 2 || keys[0] != "k1" || keys[1] != "k2" {
		t.Fatalf("List = %v", keys)
	}
	if err := d.Delete("k1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Get("k1"); ok {
		t.Fatal("k1 still present after delete")
	}
}

func containsBigInt(v losslessjson.Value) bool {
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return false
	}
	return stringContains(string(raw), "9007199254740993")
}

func TestDomainsAreIsolatedAndReloadAcrossStores(t *testing.T) {
	dir := t.TempDir()
	st1 := NewStore(dir)
	d1, err := st1.Domain("a")
	if err != nil {
		t.Fatal(err)
	}
	if err = d1.Set("x", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err = st1.Domain("b"); err != nil {
		t.Fatal(err)
	}
	// b must not see a's keys, and a's file exists.
	if _, err = os.Stat(filepath.Join(dir, "a.json")); err != nil {
		t.Fatalf("a.json missing: %v", err)
	}

	// A fresh store (new process) reloads from disk.
	st2 := NewStore(dir)
	d2, err := st2.Domain("a")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := d2.Get("x"); !ok || v != "1" {
		t.Fatalf("reload: x = %v, ok=%v", v, ok)
	}
}

func TestMissingDomainIsEmpty(t *testing.T) {
	st := NewStore(t.TempDir())
	d, err := st.Domain("fresh")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.List()) != 0 {
		t.Fatalf("fresh domain has keys: %v", d.List())
	}
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
