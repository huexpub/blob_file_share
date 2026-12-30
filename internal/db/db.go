package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

const Schema = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS shares (
    id                TEXT PRIMARY KEY,
    kind              TEXT NOT NULL CHECK (kind IN ('text', 'file')),
    file_name         TEXT,
    content_type      TEXT NOT NULL,
    size              INTEGER NOT NULL,
    sha256            TEXT NOT NULL,
    md5               TEXT NOT NULL,
    crc32             TEXT NOT NULL,
    blob              TEXT,
    text_content      TEXT,
    markdown          INTEGER NOT NULL DEFAULT 0,
    detected_kind     TEXT,
    language          TEXT,
    extract_hash      TEXT,
    extract_salt      TEXT,
    manage_token      TEXT NOT NULL,
    created_at        INTEGER NOT NULL,
    expires_at        INTEGER,
    max_reads         INTEGER NOT NULL,
    read_count        INTEGER NOT NULL DEFAULT 0,
    last_read_at      INTEGER,
    burned_at         INTEGER,
    claim_token       TEXT,
    claim_expires_at  INTEGER,
    owner_id          TEXT,
    file_count        INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_shares_expires ON shares (expires_at);

CREATE TABLE IF NOT EXISTS share_files (
    share_id      TEXT NOT NULL REFERENCES shares (id) ON DELETE CASCADE,
    idx           INTEGER NOT NULL,
    file_name     TEXT NOT NULL,
    content_type  TEXT NOT NULL,
    size          INTEGER NOT NULL,
    sha256        TEXT NOT NULL,
    md5           TEXT NOT NULL,
    crc32         TEXT NOT NULL,
    blob          TEXT NOT NULL,
    detected_kind TEXT,
    language      TEXT,
    PRIMARY KEY (share_id, idx)
);

CREATE TABLE IF NOT EXISTS ota_tokens (
    token        TEXT PRIMARY KEY,
    share_id     TEXT NOT NULL REFERENCES shares (id) ON DELETE CASCADE,
    label        TEXT,
    max_uses     INTEGER NOT NULL,
    uses         INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER,
    last_used_at INTEGER
);

CREATE INDEX IF NOT EXISTS idx_ota_share ON ota_tokens (share_id);

CREATE TABLE IF NOT EXISTS events (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    at       INTEGER NOT NULL,
    share_id TEXT,
    kind     TEXT NOT NULL,
    ip       TEXT,
    detail   TEXT
);

CREATE INDEX IF NOT EXISTS idx_events_at ON events (at);

CREATE TABLE IF NOT EXISTS api_tokens (
    token_hash   TEXT PRIMARY KEY,
    owner_id     TEXT NOT NULL,
    label        TEXT,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
);

CREATE INDEX IF NOT EXISTS idx_api_tokens_owner ON api_tokens (owner_id);
`

type columnMigration struct {
	name       string
	definition string
}

var migrations = map[string][]columnMigration{
	"shares": {
		{"markdown", "INTEGER NOT NULL DEFAULT 0"},
		{"detected_kind", "TEXT"},
		{"language", "TEXT"},
		{"claim_token", "TEXT"},
		{"claim_expires_at", "INTEGER"},
		{"owner_id", "TEXT"},
		{"file_count", "INTEGER NOT NULL DEFAULT 0"},
	},
}

// DB wraps *sql.DB with serialized BEGIN IMMEDIATE transactions for atomic burn-after-read.
type DB struct {
	sqlDB   *sql.DB
	writeMu sync.Mutex
}

// Open initializes the SQLite database (WAL mode, foreign keys, schema + migrations).
func Open(dbPath string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	// Enable foreign_keys and busy_timeout on every connection via DSN pragmas.
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", dbPath)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Keep a single connection in WAL mode for predictable SQLite locking and zero SQLITE_BUSY flakiness.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if _, err := sqlDB.Exec(Schema); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := migrate(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &DB{sqlDB: sqlDB}, nil
}

func (d *DB) Close() error {
	if d == nil || d.sqlDB == nil {
		return nil
	}
	return d.sqlDB.Close()
}

// SQL returns the underlying *sql.DB for read-only queries.
func (d *DB) SQL() *sql.DB {
	return d.sqlDB
}

// Queryer is implemented by both *sql.DB and *sql.Conn.
type Queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

// ConnQueryer adapts *sql.Conn (which takes context) to Queryer.
type ConnQueryer struct {
	conn *sql.Conn
	ctx  context.Context
}

func (c *ConnQueryer) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(c.ctx, query, args...)
}

func (c *ConnQueryer) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(c.ctx, query, args...)
}

func (c *ConnQueryer) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(c.ctx, query, args...)
}

// Transaction executes fn inside a serialized BEGIN IMMEDIATE transaction.
func (d *DB) Transaction(fn func(q Queryer) error) (err error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	ctx := context.Background()
	conn, err := d.sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
			panic(r)
		}
		if err != nil {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
			return
		}
		if _, cErr := conn.ExecContext(ctx, "COMMIT"); cErr != nil {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
			err = cErr
		}
	}()

	err = fn(&ConnQueryer{conn: conn, ctx: ctx})
	return err
}

func migrate(sqlDB *sql.DB) error {
	for table, cols := range migrations {
		rows, err := sqlDB.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
		if err != nil {
			return err
		}
		existing := make(map[string]struct{})
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull int
			var dflt sql.NullString
			var pk int
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			existing[name] = struct{}{}
		}
		_ = rows.Close()

		for _, col := range cols {
			if _, ok := existing[col.name]; !ok {
				if _, err := sqlDB.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col.name, col.definition)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
