// SQLite schema management for the disposable derived FTS5 index.
//
// The index database is a *separate* file from session-persistence —
// dsh's "derived index, never the source store" principle. A
// hard-coded application id (SESSION_QUERY_SQLITE_APPLICATION_ID =
// 0x44534851) prevents the index from opening or rewriting an
// unrelated database. Any non-empty database that lacks this id is
// rejected outright.
//
// schemaVersion is bumped only on backward-incompatible changes (column
// adds, table drops). On version mismatch, the schema is reset in
// place: every known table is dropped and rebuilt from scratch. Unknown
// tables are refused (refuses "this is not our database").
//
// File creation uses 0o700 / 0o600 on POSIX to match dsh's owner-only
// default. On Windows the umask is not enforced; the harness home dir
// already has restrictive DACL.

package sessionquerysqlite

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	// Pure-Go SQLite driver; modernc.org/sqlite registers itself as
	// "sqlite" under database/sql. CGO_ENABLED=0 builds stay green.
	_ "modernc.org/sqlite"
)

// ApplicationID is the SQLite application_id stamped into the index
// header. Mirrors dsh SESSION_QUERY_SQLITE_APPLICATION_ID = 0x44534851
// (the ASCII bytes "DSHQ").
const ApplicationID = 0x44534851

// SchemaVersion is the current schema version. Bump when changing the
// table set; rows with a different version are reset in place.
const SchemaVersion = 8

// derivedUserTables is the closed list of tables that the derived index
// owns. Anything else (unknown tables) → refuse to open.
var derivedUserTables = map[string]bool{
	"search_state":           true,
	"persisted_sessions":     true,
	"persisted_docs":         true,
	"persisted_docs_data":    true,
	"persisted_docs_idx":     true,
	"persisted_docs_content": true,
	"persisted_docs_docsize": true,
	"persisted_docs_config":  true,
}

// openSearchDatabase opens (or creates) the derived index database at
// path. journalMode is one of the closed JournalMode values; "" means
// wal (the default).
//
// Path may be ":memory:" for ephemeral test indexes; on disk it is
// created with owner-only permissions if missing. Returns the *sql.DB
// handle plus a disposer the caller must invoke on shutdown.
//
// dsh parity: openSearchDatabase(path, journalMode) → DatabaseSync.
func openSearchDatabase(path, journalMode string) (*sql.DB, error) {
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("session-search: resolve path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			return nil, fmt.Errorf("session-search: mkdir: %w", err)
		}
		if err := createDatabaseFile(abs); err != nil {
			return nil, err
		}
		path = abs
	}
	if journalMode == "" {
		journalMode = string(JournalWal)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("session-search: open: %w", err)
	}
	if err := initSchema(db, journalMode); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// createDatabaseFile exclusively creates the index file with 0o600
// permissions; ignores EEXIST (file already exists).
func createDatabaseFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return fmt.Errorf("session-search: create file: %w", err)
	}
	return f.Close()
}

// initSchema reads application_id + user_version from the SQLite header
// and either rejects the file (foreign), accepts it (known), or resets
// it (version mismatch).
func initSchema(db *sql.DB, journalMode string) error {
	appID, userVer, userTables, err := readHeader(db)
	if err != nil {
		return err
	}
	// Refuse foreign databases.
	if appID != 0 && appID != ApplicationID {
		return fmt.Errorf("session-search database belongs to another application (application_id=0x%x)", appID)
	}
	// Refuse a non-empty database that lacks our application id — this
	// catches the user pointing path at a session-persistence database
	// or some other SQLite file.
	if appID == 0 && len(userTables) > 0 {
		return fmt.Errorf("session-search database is not an empty or recognized derived index")
	}
	// Our database; verify user tables are a subset of derivedUserTables.
	if appID == ApplicationID && len(userTables) > 0 {
		unknown := unknownTables(userTables)
		if len(unknown) > 0 {
			return fmt.Errorf("session-search database has unrecognized user tables: %v", unknown)
		}
		// Version mismatch → reset in place.
		if userVer != SchemaVersion {
			if err := resetDerivedSchema(db, userTables); err != nil {
				return err
			}
		}
	}
	if _, err := db.Exec("PRAGMA journal_mode = " + journalMode); err != nil {
		return fmt.Errorf("session-search: set journal_mode: %w", err)
	}
	if err := ensurePersistentSchema(db); err != nil {
		return err
	}
	if err := ensureTemporarySchema(db); err != nil {
		return err
	}
	// TEMP tables are connection-scoped in SQLite; cap the connection
	// pool at 1 so the test inserts (one conn) and the FTS5 queries
	// (same conn) see the same live_docs / live_sessions rows.
	db.SetMaxOpenConns(1)
	return nil
}

// readHeader reads application_id, user_version, and the user table list.
// Application id 0 + zero tables → fresh database (initial open).
func readHeader(db *sql.DB) (int, int, []string, error) {
	var appID, userVer int
	row := db.QueryRow("PRAGMA application_id")
	if err := row.Scan(&appID); err != nil {
		return 0, 0, nil, fmt.Errorf("session-search: read application_id: %w", err)
	}
	row = db.QueryRow("PRAGMA user_version")
	if err := row.Scan(&userVer); err != nil {
		return 0, 0, nil, fmt.Errorf("session-search: read user_version: %w", err)
	}
	tables, err := listUserTables(db)
	if err != nil {
		return 0, 0, nil, err
	}
	return appID, userVer, tables, nil
}

// listUserTables returns user tables (excluding sqlite_*) sorted by name.
func listUserTables(db *sql.DB) ([]string, error) {
	rows, err := db.Query(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name",
	)
	if err != nil {
		return nil, fmt.Errorf("session-search: list tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// unknownTables returns the subset of tables not in derivedUserTables.
func unknownTables(tables []string) []string {
	var out []string
	for _, t := range tables {
		if !derivedUserTables[t] {
			out = append(out, t)
		}
	}
	return out
}

// resetDerivedSchema drops every known table and resets user_version to 0.
// Caller must follow with ensurePersistentSchema.
func resetDerivedSchema(db *sql.DB, tables []string) error {
	for _, name := range tables {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + quoteIdentifier(name)); err != nil {
			return fmt.Errorf("session-search: drop %s: %w", name, err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = 0"); err != nil {
		return err
	}
	return nil
}

// ensurePersistentSchema creates the persistent tables (search_state,
// persisted_sessions, persisted_docs) and stamps application_id +
// user_version. Idempotent.
func ensurePersistentSchema(db *sql.DB) error {
	if _, err := db.Exec(fmt.Sprintf("PRAGMA application_id = %d", ApplicationID)); err != nil {
		return err
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS search_state (
			singleton         INTEGER PRIMARY KEY CHECK (singleton = 1),
			global_generation INTEGER NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("session-search: create search_state: %w", err)
	}
	if _, err := db.Exec(`
		INSERT OR IGNORE INTO search_state (singleton, global_generation) VALUES (1, 0)
	`); err != nil {
		return err
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS persisted_sessions (
			id               TEXT PRIMARY KEY,
			version          INTEGER NOT NULL,
			created_at       INTEGER NOT NULL,
			cwd              TEXT,
			parent_session   TEXT,
			seed_length      INTEGER,
			delegation_depth INTEGER,
			agent_preset     TEXT,
			revision         TEXT NOT NULL,
			generation       INTEGER NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("session-search: create persisted_sessions: %w", err)
	}
	if _, err := db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS persisted_docs USING fts5(
			text,
			session_id UNINDEXED,
			seq UNINDEXED,
			type UNINDEXED,
			time UNINDEXED,
			surface UNINDEXED,
			codepoint_length UNINDEXED,
			tokenize = 'unicode61'
		)
	`); err != nil {
		return fmt.Errorf("session-search: create persisted_docs: %w", err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		return err
	}
	return nil
}

// ensureTemporarySchema creates the connection-local TEMP tables that
// shadow the persistent index for the lifetime of one connection.
// dsh parity temp.live_sessions + temp.live_docs.
func ensureTemporarySchema(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TEMP TABLE IF NOT EXISTS live_sessions (
			id               TEXT PRIMARY KEY,
			version          INTEGER NOT NULL,
			created_at       INTEGER NOT NULL,
			cwd              TEXT,
			parent_session   TEXT,
			seed_length      INTEGER,
			delegation_depth INTEGER,
			agent_preset     TEXT,
			fingerprint      TEXT NOT NULL,
			persisted        INTEGER NOT NULL CHECK (persisted IN (0, 1)),
			generation       INTEGER NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("session-search: create live_sessions: %w", err)
	}
	if _, err := db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS temp.live_docs USING fts5(
			text,
			session_id UNINDEXED,
			seq UNINDEXED,
			type UNINDEXED,
			time UNINDEXED,
			surface UNINDEXED,
			codepoint_length UNINDEXED,
			tokenize = 'unicode61'
		)
	`); err != nil {
		return fmt.Errorf("session-search: create live_docs: %w", err)
	}
	return nil
}

// quoteIdentifier is the standard SQL identifier double-quote escape.
// Identifiers in this module are all literal — never caller-controlled —
// so this is defense-in-depth only.
func quoteIdentifier(s string) string {
	out := make([]byte, 0, len(s)+2)
	out = append(out, '"')
	for _, r := range s {
		if r == '"' {
			out = append(out, '"', '"')
		} else {
			out = append(out, byte(r))
		}
	}
	out = append(out, '"')
	return string(out)
}
