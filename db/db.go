// Package db owns the SQLite database file and the schema/cleanup helpers.
package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	// Registers the pure-Go (CGO-free) "sqlite" driver with database/sql.
	_ "modernc.org/sqlite"
)

// Open opens (creating if needed) the SQLite database at path.
//
// Every pooled connection gets the same pragmas: WAL lets API reads run
// concurrently with the ping worker's writes, busy_timeout makes a writer
// wait for the lock instead of failing with SQLITE_BUSY, and
// synchronous=NORMAL is the standard durability trade-off under WAL (a power
// loss can drop the last few commits, never corrupt the file).
func Open(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}

	// database/sql keeps only 2 idle connections by default, so a burst of
	// requests would open (and re-run the pragmas on) fresh SQLite
	// connections, then throw them away. A small fixed pool stays warm; WAL
	// allows its readers to run alongside the single writer.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	// Fail fast at startup if the file can't be opened.
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Migrate creates the latency_history table if it does not already exist.
// Running it repeatedly is safe. WITHOUT ROWID stores rows in primary-key
// order, so per-channel range scans read contiguous pages.
func Migrate(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS latency_history (
			world       TEXT    NOT NULL,
			channel     INTEGER NOT NULL,
			recorded_at INTEGER NOT NULL,
			latency_ms  REAL    NOT NULL,
			PRIMARY KEY (world, channel, recorded_at)
		) WITHOUT ROWID;
	`)
	return err
}

// CleanupOldRows deletes history rows older than the retention window and
// returns how many rows were removed.
func CleanupOldRows(ctx context.Context, db *sql.DB, retention time.Duration) (int64, error) {
	cutoff := time.Now().Add(-retention).UnixMilli()

	result, err := db.ExecContext(ctx, `DELETE FROM latency_history WHERE recorded_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
