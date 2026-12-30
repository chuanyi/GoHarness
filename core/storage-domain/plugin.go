// Package storagedomain is the Go port of
// @deepseek-ai/dsh-storage-domain: the typed domain data form on top of
// the storage seam. A host package declares a domain once (name, format
// version, per-table record validators), and consumers open it through
// `ctx.storageDomain` to read + durably write records with synchronous
// in-memory reads and per-write durability.
//
// In-memory state is authoritative; the medium is the durable projection.
// Every write queues on one per-domain write chain: backend durability
// first, then memory mutation, then a `domain/changed` event emission in
// write order.
package storagedomain

import (
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/storage"
)

// PluginName is the cordis plugin name (dsh: 'storage-domain').
const PluginName = "storage-domain"

// ServiceName is the cordis service key (dsh ctx.storageDomain).
const ServiceName = "storageDomain"

// EventDomainChanged is the emit fired after each successful write (dsh
// domain/changed).
var EventDomainChanged = cordis.NewEmitEvent[DomainChangePayload]("domain/changed")

// DomainChangePayload is the event payload (dsh domain/changed payload).
type DomainChangePayload struct {
	Domain  string
	Table   string
	Key     string
	Op      ChangeOp
	Version int
}

// ChangeOp is the operation enum (dsh DomainChangeOp).
type ChangeOp string

const (
	OpPut    ChangeOp = "put"
	OpDelete ChangeOp = "delete"
	OpUpdate ChangeOp = "update"
)

// FieldSpec declares one record field's name + type tag (dsh record schema
// field — the Go adaptation uses a primitive tag vocabulary since we
// don't ship schemastery here).
type FieldSpec struct {
	Name string
	Type FieldType
	// Required marks a field that must be present on every record.
	Required bool
}

// FieldType is the field-type tag.
type FieldType string

const (
	FieldString  FieldType = "string"
	FieldNumber  FieldType = "number"
	FieldBoolean FieldType = "boolean"
	FieldObject  FieldType = "object"
	FieldAny     FieldType = "any"
)

// TableSpec declares one table's fields.
type TableSpec struct {
	Name   string
	Fields []FieldSpec
}

// DomainSpec is the declaring package's typed handle (dsh DomainSpec).
type DomainSpec struct {
	Name    string
	Version int
	Tables  []TableSpec
}

// Facility is the ctx service (dsh DomainFacility).
type Facility struct {
	ctx     *cordis.Context
	store   *storage.Store
	mu      sync.Mutex
	open    map[string]*Domain
	closing map[string]*Domain
}

// Plugin is the registered Plugin (dsh name 'storage-domain', inject ['storage']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"storage"},
		Apply: func(ctx *cordis.Context, _ any) error {
			store, ok := cordis.GetAs[*storage.Store](ctx, "storage")
			if !ok {
				return fmt.Errorf("storage-domain: storage service missing")
			}
			f := &Facility{
				ctx:     ctx,
				store:   store,
				open:    map[string]*Domain{},
				closing: map[string]*Domain{},
			}
			if _, err := ctx.Provide(ServiceName, f, nil); err != nil {
				return err
			}
			return nil
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// Open opens one domain. Returns already-open / invalid-record failures
// (dsh DomainFacility.open error codes).
func (f *Facility) Open(spec DomainSpec) (*Domain, error) {
	if spec.Name == "" {
		return nil, fmt.Errorf("storage-domain: domain name must be non-empty")
	}
	if spec.Version < 1 {
		return nil, fmt.Errorf("storage-domain: domain version must be >= 1")
	}
	f.mu.Lock()
	if _, exists := f.open[spec.Name]; exists {
		f.mu.Unlock()
		return nil, fmt.Errorf("storage-domain: domain %q is already open", spec.Name)
	}
	if _, closing := f.closing[spec.Name]; closing {
		f.mu.Unlock()
		return nil, fmt.Errorf("storage-domain: domain %q is already open", spec.Name)
	}
	tables := map[string]*TableSpec{}
	for i := range spec.Tables {
		t := &spec.Tables[i]
		if t.Name == "" {
			f.mu.Unlock()
			return nil, fmt.Errorf("storage-domain: table name must be non-empty")
		}
		if _, dup := tables[t.Name]; dup {
			f.mu.Unlock()
			return nil, fmt.Errorf("storage-domain: duplicate table name %q", t.Name)
		}
		tables[t.Name] = t
	}
	// Load the underlying storage domain (loads JSON lazily on first
	// access; we trigger load + validate every record here).
	storageDom, err := f.store.Domain(spec.Name)
	if err != nil {
		f.mu.Unlock()
		return nil, fmt.Errorf("storage-domain: open %q: %w", spec.Name, err)
	}
	domain := &Domain{
		facility: f,
		spec:     spec,
		tables:   tables,
		store:    storageDom,
		data:     map[string]map[string]any{},
	}
	for tableName, tableSpec := range tables {
		records := map[string]any{}
		// The underlying storage is a flat key→record map; we adopt the
		// convention that every key belongs to the FIRST declared table
		// (dsh: per-table isolation is a backend concern; here we run
		// the simplest single-table-per-domain layout).
		for _, key := range storageDom.List() {
			raw, ok := storageDom.Get(key)
			if !ok {
				continue
			}
			rec, ok := raw.(map[string]any)
			if !ok {
				f.mu.Unlock()
				return nil, fmt.Errorf("storage-domain: invalid record %s/%s: not a map", tableName, key)
			}
			if err := validateRecord(tableSpec, rec); err != nil {
				f.mu.Unlock()
				return nil, fmt.Errorf("storage-domain: invalid record in %s[%s]: %w", tableName, key, err)
			}
			records[key] = rec
		}
		domain.data[tableName] = records
	}
	f.open[spec.Name] = domain
	f.mu.Unlock()
	return domain, nil
}

// Domain is one open typed namespace (dsh Domain).
type Domain struct {
	facility *Facility
	spec     DomainSpec
	tables   map[string]*TableSpec
	store    *storage.Domain
	data     map[string]map[string]any // table → key → record

	mu      sync.Mutex
	writeCh chan func()
	version int
	closed  bool
}

// RecordCount returns the number of records currently held in memory for
// one table (diagnostic surface — host.runtimeStats uses this to surface
// the eager-loaded projection cache footprint).
func (d *Domain) RecordCount(table string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.data[table])
}

// estRecordBytes is the rough Go-heap cost of one storage-domain record
// after the JSON-file deserialization that populates d.data. Conservative
// upper bound (records carry rows of `{ver, seq, val}` triples; typical
// projection row is well under 1 KB). Diagnostic surface only.
const estRecordBytes = 200

// Bytes estimates the Go-heap footprint of one table's records. Cheap
// O(N_records) walk; never on the hot path.
func (d *Domain) Bytes(table string) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return int64(len(d.data[table])) * estRecordBytes
}

// TableNames returns the names of every declared table on this domain
// (diagnostic surface — host.runtimeStats walks all tables to sum
// their footprint without needing to know the names up-front).
func (d *Domain) TableNames() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.tables))
	for n := range d.tables {
		out = append(out, n)
	}
	return out
}

// Table returns a handle for one table (dsh Domain.table).
func (d *Domain) Table(name string) (*Table, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrClosed
	}
	if _, ok := d.tables[name]; !ok {
		return nil, fmt.Errorf("storage-domain: table %q is not declared in domain %q", name, d.spec.Name)
	}
	return &Table{domain: d, name: name}, nil
}

// Close releases the domain (dsh Domain.close).
func (d *Domain) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()
	d.facility.mu.Lock()
	delete(d.facility.open, d.spec.Name)
	d.facility.closing[d.spec.Name] = d
	d.facility.mu.Unlock()
	// Drain any pending writes (best-effort — the chain may already be idle).
	d.mu.Lock()
	if d.writeCh != nil {
		close(d.writeCh)
	}
	d.mu.Unlock()
	d.facility.mu.Lock()
	delete(d.facility.closing, d.spec.Name)
	d.facility.mu.Unlock()
	return nil
}

// runWriter is the per-domain write-chain pump (one goroutine per domain).
func (d *Domain) runWriter() {
	for fn := range d.writeCh {
		fn()
	}
}

// Table is one table handle (dsh DomainTable).
type Table struct {
	domain *Domain
	name   string
}

// Name returns the table's name (dsh DomainTable.name).
func (t *Table) Name() string { return t.name }

// Get returns the current record (synchronous, in-memory authoritative).
func (t *Table) Get(key string) (any, bool) {
	t.domain.mu.Lock()
	defer t.domain.mu.Unlock()
	v, ok := t.domain.data[t.name][key]
	return v, ok
}

// Put writes a record durably and emits domain/changed.
func (t *Table) Put(key string, record any) error {
	if err := validateRecord(t.domain.tables[t.name], record); err != nil {
		return fmt.Errorf("%w: %v", errInvalid, err)
	}
	return t.domain.enqueue(func() {
		t.domain.mu.Lock()
		if t.domain.closed {
			t.domain.mu.Unlock()
			return
		}
		// Persist first; reject leaves memory untouched.
		if err := t.domain.store.Set(key, record); err != nil {
			t.domain.mu.Unlock()
			return
		}
		t.domain.data[t.name][key] = record
		t.domain.version++
		version := t.domain.version
		t.domain.mu.Unlock()
		cordis.Emit(t.domain.facility.ctx, EventDomainChanged, DomainChangePayload{
			Domain:  t.domain.spec.Name,
			Table:   t.name,
			Key:     key,
			Op:      OpPut,
			Version: version,
		})
	})
}

// Delete removes a record durably and emits domain/changed.
func (t *Table) Delete(key string) error {
	return t.domain.enqueue(func() {
		t.domain.mu.Lock()
		if t.domain.closed {
			t.domain.mu.Unlock()
			return
		}
		if _, ok := t.domain.data[t.name][key]; !ok {
			t.domain.mu.Unlock()
			return
		}
		if err := t.domain.store.Delete(key); err != nil {
			t.domain.mu.Unlock()
			return
		}
		delete(t.domain.data[t.name], key)
		t.domain.version++
		version := t.domain.version
		t.domain.mu.Unlock()
		cordis.Emit(t.domain.facility.ctx, EventDomainChanged, DomainChangePayload{
			Domain:  t.domain.spec.Name,
			Table:   t.name,
			Key:     key,
			Op:      OpDelete,
			Version: version,
		})
	})
}

// Update applies a transform to an existing record.
func (t *Table) Update(key string, transform func(any) any) error {
	if transform == nil {
		return fmt.Errorf("storage-domain: update transform is nil")
	}
	return t.domain.enqueue(func() {
		t.domain.mu.Lock()
		if t.domain.closed {
			t.domain.mu.Unlock()
			return
		}
		cur, ok := t.domain.data[t.name][key]
		if !ok {
			t.domain.mu.Unlock()
			return
		}
		next := transform(cur)
		if err := validateRecord(t.domain.tables[t.name], next); err != nil {
			t.domain.mu.Unlock()
			return
		}
		if err := t.domain.store.Set(key, next); err != nil {
			t.domain.mu.Unlock()
			return
		}
		t.domain.data[t.name][key] = next
		t.domain.version++
		version := t.domain.version
		t.domain.mu.Unlock()
		cordis.Emit(t.domain.facility.ctx, EventDomainChanged, DomainChangePayload{
			Domain:  t.domain.spec.Name,
			Table:   t.name,
			Key:     key,
			Op:      OpUpdate,
			Version: version,
		})
	})
}

// enqueue queues fn on the per-domain write chain.
func (d *Domain) enqueue(fn func()) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrClosed
	}
	if d.writeCh == nil {
		d.writeCh = make(chan func(), 1024)
		go d.runWriter()
	}
	ch := d.writeCh
	d.mu.Unlock()
	ch <- fn
	return nil
}

// validateRecord enforces the table spec's required-field contract.
func validateRecord(spec *TableSpec, record any) error {
	m, ok := record.(map[string]any)
	if !ok {
		return fmt.Errorf("record is not a map: %T", record)
	}
	for _, f := range spec.Fields {
		v, present := m[f.Name]
		if f.Required && !present {
			return fmt.Errorf("missing required field %q", f.Name)
		}
		if !present {
			continue
		}
		if !fieldTypeMatches(f.Type, v) {
			return fmt.Errorf("field %q has wrong type: expected %s", f.Name, f.Type)
		}
	}
	return nil
}

// fieldTypeMatches is a lightweight runtime type check (dsh zod type
// gate).
func fieldTypeMatches(t FieldType, v any) bool {
	switch t {
	case FieldString:
		_, ok := v.(string)
		return ok
	case FieldNumber:
		switch v.(type) {
		case int, int64, float64:
			return true
		}
		return false
	case FieldBoolean:
		_, ok := v.(bool)
		return ok
	case FieldObject:
		_, ok := v.(map[string]any)
		return ok
	case FieldAny:
		return true
	default:
		return true
	}
}

// ErrClosed is returned when a domain is used after Close.
var ErrClosed = fmt.Errorf("storage-domain: domain is closed")

// ErrInvalidRecord wraps a schema rejection (dsh invalid-record).
type ErrInvalidRecord struct{ Err error }

func (e *ErrInvalidRecord) Error() string {
	return fmt.Sprintf("storage-domain: invalid record: %v", e.Err)
}
func (e *ErrInvalidRecord) Unwrap() error { return e.Err }

// errInvalid is a sentinel value used in Put return values (avoid
// repeating the wrap at every call site).
var errInvalid = fmt.Errorf("storage-domain: invalid record")
