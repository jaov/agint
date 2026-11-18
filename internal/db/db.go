// Package db owns the SQLite schema, its idempotent migration, and plain SQL
// queries. There is no ORM and no query builder.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	sqlite "modernc.org/sqlite"
)

// DB is the agint database handle.
type DB struct {
	sql *sql.DB
}

// Open opens (and migrates) the SQLite database at path.
func Open(ctx context.Context, path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path %q: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	// A single connection keeps the tiny workload free of SQLITE_BUSY while
	// still allowing WAL readers through one serialized handle.
	escaped := (&url.URL{Path: abs}).EscapedPath()
	dsn := "file:" + escaped +
		"?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"

	handle, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database %q: %w", abs, err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)

	if err := handle.PingContext(ctx); err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("ping database %q: %w", abs, err)
	}

	d := &DB{sql: handle}
	if err := d.migrate(ctx); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the database handle.
func (d *DB) Close() error {
	if err := d.sql.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}
	return nil
}

var migration = []string{
	`CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT UNIQUE NOT NULL,
		api_token_hash TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`,
	`CREATE TABLE IF NOT EXISTS ssh_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		public_key TEXT UNIQUE NOT NULL,
		fingerprint TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS repositories (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		owner_id INTEGER NOT NULL,
		default_branch TEXT NOT NULL DEFAULT 'main',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(owner_id, name),
		FOREIGN KEY(owner_id) REFERENCES users(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS webhooks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER NOT NULL,
		target_url TEXT NOT NULL,
		secret TEXT NOT NULL,
		FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS issues (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER NOT NULL,
		number INTEGER NOT NULL,
		author_id INTEGER NOT NULL,
		title TEXT NOT NULL,
		body TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'open',
		created_at TEXT NOT NULL,
		closed_at TEXT,
		UNIQUE(repo_id, number),
		FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE,
		FOREIGN KEY(author_id) REFERENCES users(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS pulls (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER NOT NULL,
		number INTEGER NOT NULL,
		author_id INTEGER NOT NULL,
		title TEXT NOT NULL,
		body TEXT NOT NULL,
		base_branch TEXT NOT NULL,
		base_sha TEXT NOT NULL,
		head_branch TEXT NOT NULL,
		head_sha TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'open',
		additions INTEGER NOT NULL DEFAULT 0,
		deletions INTEGER NOT NULL DEFAULT 0,
		files INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		merged_at TEXT,
		merged_sha TEXT,
		UNIQUE(repo_id, number),
		FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE,
		FOREIGN KEY(author_id) REFERENCES users(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE IF NOT EXISTS pull_revisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pull_id INTEGER NOT NULL,
		head_sha TEXT NOT NULL,
		created_at TEXT NOT NULL,
		UNIQUE(pull_id, head_sha),
		FOREIGN KEY(pull_id) REFERENCES pulls(id) ON DELETE CASCADE
	)`,
	`CREATE INDEX IF NOT EXISTS idx_users_token ON users(api_token_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_webhooks_repo ON webhooks(repo_id)`,
	`CREATE INDEX IF NOT EXISTS idx_issues_repo_state ON issues(repo_id, state, number)`,
	`CREATE INDEX IF NOT EXISTS idx_pulls_repo_state ON pulls(repo_id, state, number)`,
	`CREATE INDEX IF NOT EXISTS idx_pull_revisions_pull ON pull_revisions(pull_id, id)`,
}

func (d *DB) migrate(ctx context.Context) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range migration {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate schema: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

// ErrNotFound reports a missing row. Callers map it to HTTP 404.
var ErrNotFound = errors.New("not found")

// IsConflict reports whether err is a SQLite uniqueness violation.
func IsConflict(err error) bool {
	var sqlErr *sqlite.Error
	if errors.As(err, &sqlErr) {
		return sqlErr.Code()&0xff == 19 // SQLITE_CONSTRAINT
	}
	return false
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return fmt.Errorf("%s: %w", what, err)
}
