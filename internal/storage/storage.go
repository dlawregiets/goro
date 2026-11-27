// Package storage is the SQLite persistence layer shared by the proxy and
// admin packages.
package storage

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// timeLayout is fixed-width so timestamp strings sort chronologically in SQL.
// RFC3339Nano drops trailing fractional zeros and therefore does not.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// formatTime encodes t for storage.
func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// parseTime decodes a stored timestamp.
func parseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }

// ErrNotFound is returned when a lookup matches no row.
var ErrNotFound = errors.New("not found")

//go:embed schema.sql
var schema string

// DB owns the SQLite connection pool.
type DB struct {
	sql *sql.DB
}

// Open opens (creating if needed) the SQLite database at path and applies the
// schema. It is safe to call repeatedly on the same file.
//
// Pragmas ride on the DSN so every pooled connection gets them, not just the
// first one.
func Open(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if _, err := conn.Exec(schema); err != nil {
		conn.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &DB{sql: conn}, nil
}

// Close closes the database.
func (db *DB) Close() error {
	return db.sql.Close()
}
