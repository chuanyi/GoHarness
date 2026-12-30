// Package storage is the Go port of @deepseek-ai/dsh-storage (JSON backend
// subset): the ctx service "storage" — domain-scoped key-value storage
// persisted as lossless JSON files under $GOHARNESS_HOME/storages.
//
// Phase 2b scope: one file per domain, atomic rewrite per mutation, lazy
// load. The sqlite backend and the storageDomain service arrive later.
package storage

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/util/atomicfile"
	"go-harness/util/losslessjson"
)

// homeProvider is the boot home service shape (interface avoids a boot
// import cycle).
type homeProvider interface {
	DirPath() string
}

// Store is the ctx service "storage" (dsh Storage).
type Store struct {
	dir string

	mu      sync.Mutex
	domains map[string]*Domain
	writeMu sync.Mutex // serializes file writes
}

// Domain is one scoped key-value namespace (dsh StorageDomain subset).
type Domain struct {
	store *Store
	name  string

	mu     sync.Mutex
	data   map[string]losslessjson.Value
	loaded bool
}

// NewStore creates the service persisting under dir.
func NewStore(dir string) *Store {
	return &Store{dir: dir, domains: map[string]*Domain{}}
}

// Dir returns the storage directory.
func (st *Store) Dir() string { return st.dir }

// Domain resolves (lazily loading) one domain namespace.
func (st *Store) Domain(name string) (*Domain, error) {
	st.mu.Lock()
	d, ok := st.domains[name]
	if !ok {
		d = &Domain{store: st, name: name, data: map[string]losslessjson.Value{}}
		st.domains[name] = d
	}
	st.mu.Unlock()

	d.mu.Lock()
	loaded := d.loaded
	d.mu.Unlock()
	if loaded {
		return d, nil
	}
	if err := d.load(); err != nil {
		return nil, err
	}
	return d, nil
}

// Get reads a key (lossless value).
func (d *Domain) Get(key string) (losslessjson.Value, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.data[key]
	return v, ok
}

// Set writes a key and persists the domain.
func (d *Domain) Set(key string, v losslessjson.Value) error {
	d.mu.Lock()
	d.data[key] = v
	d.mu.Unlock()
	return d.store.write(d)
}

// Delete removes a key and persists the domain.
func (d *Domain) Delete(key string) error {
	d.mu.Lock()
	_, ok := d.data[key]
	if ok {
		delete(d.data, key)
	}
	d.mu.Unlock()
	if !ok {
		return nil
	}
	return d.store.write(d)
}

// List returns the keys of the domain (sorted).
func (d *Domain) List() []string {
	d.mu.Lock()
	out := make([]string, 0, len(d.data))
	for k := range d.data {
		out = append(out, k)
	}
	d.mu.Unlock()
	slices.Sort(out)
	return out
}

// load reads the domain file if present.
func (d *Domain) load() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.loaded {
		return nil
	}
	data, err := os.ReadFile(d.store.filePath(d.name))
	if err != nil {
		if os.IsNotExist(err) {
			d.loaded = true
			return nil
		}
		return fmt.Errorf("storage: %w", err)
	}
	v, err := losslessjson.Unmarshal(data)
	if err != nil {
		return fmt.Errorf("storage: domain %s: %w", d.name, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("storage: domain %s: not an object", d.name)
	}
	d.data = m
	d.loaded = true
	return nil
}

func (st *Store) filePath(name string) string {
	return filepath.Join(st.dir, name+".json")
}

// write persists one domain atomically.
func (st *Store) write(d *Domain) error {
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	if err := os.MkdirAll(st.dir, 0o755); err != nil {
		return err
	}
	d.mu.Lock()
	data := maps.Clone(d.data)
	d.mu.Unlock()
	raw, err := losslessjson.Marshal(data)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return atomicWrite(st.filePath(d.name), raw)
}

func atomicWrite(path string, data []byte) error {
	// Windows-safe: a rename refused by an open reader is retried.
	return atomicfile.WriteFile(path, data)
}

func init() { loader.Register("storage", Plugin()) }

// Plugin provides the storage service (dsh: Storage extends Service).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "storage",
		Inject: []string{"home"},
		Apply: func(ctx *cordis.Context, config any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("storage: home service missing")
			}
			dir := filepath.Join(home.DirPath(), "storages")
			if m, ok := config.(map[string]any); ok {
				if d, ok := m["dir"].(string); ok && d != "" {
					dir = d
				}
			}
			_, err := ctx.Provide("storage", NewStore(dir), nil)
			return err
		},
	}
}
