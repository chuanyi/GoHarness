package sessionprojectioncache

// Domain spec for the persisted session-projection cache
// (`session_projcache` storage domain, per-record layout). One table
// `sessions` keyed by SessionId; each record holds the log identity
// the cache is bound to plus the projection checkpoint rows.
//
// The Go adaptation does not have schemastery/zod to validate the
// inner `rows` map; storage-domain only enforces that the top-level
// `identity` and `rows` fields are objects with required presence.
// Inner field shape is the unit author's responsibility — a row
// arrives here already validated by the unit's serialization path.

import (
	storagedomain "go-harness/core/storage-domain"
)

// Spec is the storage-domain spec for session-projection-cache
// (dsh session_projcache). One table; identity + rows required.
func Spec() storagedomain.DomainSpec {
	return storagedomain.DomainSpec{
		Name:    DomainName,
		Version: 1,
		Tables: []storagedomain.TableSpec{
			{
				Name: TableSessions,
				Fields: []storagedomain.FieldSpec{
					{Name: FieldIdentity, Type: storagedomain.FieldObject, Required: true},
					{Name: FieldRows, Type: storagedomain.FieldObject, Required: true},
				},
			},
		},
	}
}

// Domain constants (kept here so consumers don't depend on storage-domain
// internals).
const (
	DomainName    = "session_projcache"
	TableSessions = "sessions"
	FieldIdentity = "identity"
	FieldRows     = "rows"
)
