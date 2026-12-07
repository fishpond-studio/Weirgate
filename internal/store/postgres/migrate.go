// Package postgres holds the SQL primitives used by Weirgate.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// migrationLockKey serializes migrations across processes.
const migrationLockKey = 0x57450001 // "WE" + 1

// migration holds one parsed migration file pair.
type migration struct {
	version string
	up      string
}

// Migrate applies every pending *.up.sql file in dir, in filename order.
//
// The whole run happens inside a single transaction guarded by a
// transaction-scoped advisory lock, so concurrent starts cannot double-apply
// migrations and a failure rolls back cleanly.
func Migrate(ctx context.Context, db *sql.DB, dir fs.FS) error {
	migrations, err := loadMigrations(dir)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	applied, err := appliedVersions(ctx, tx)
	if err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.up); err != nil {
			return fmt.Errorf("apply migration %s: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1)`, m.version); err != nil {
			return fmt.Errorf("record migration %s: %w", m.version, err)
		}
		slog.Info("migration applied", "version", m.version)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	return nil
}

func appliedVersions(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("list applied migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

func loadMigrations(dir fs.FS) ([]migration, error) {
	if dir == nil {
		return nil, errors.New("migrations dir is nil")
	}
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations dir: %w", err)
	}

	var out []migration
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		content, err := fs.ReadFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		out = append(out, migration{
			version: strings.TrimSuffix(name, ".up.sql"),
			up:      string(content),
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// Open returns a database handle configured for this gateway.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	return OpenWithPool(ctx, dsn, PoolConfig{})
}

// PoolConfig tunes the connection pool. Zero fields take the built-in
// defaults, so an operator only sets what a load test shows they need.
type PoolConfig struct {
	// MaxOpen caps simultaneous connections. Too low serializes requests
	// behind a slot; too high overruns Postgres' own max_connections.
	MaxOpen int
	// MaxIdle keeps warm connections for reuse; usually MaxOpen/2 is right.
	MaxIdle int
	// ConnMaxLifetime recycles connections so a failed-over or restarted
	// Postgres does not keep serving stale ones.
	ConnMaxLifetime time.Duration
}

// Defaults chosen for a single-instance gateway. The pool is per process, so a
// multi-instance deployment must divide these against Postgres' limit.
const (
	defaultPoolMaxOpen     = 25
	defaultPoolMaxIdle     = 10
	defaultPoolMaxLifetime = time.Hour
)

// OpenWithPool is Open with an explicit pool configuration.
func OpenWithPool(ctx context.Context, dsn string, pool PoolConfig) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}

	maxOpen := pool.MaxOpen
	if maxOpen <= 0 {
		maxOpen = defaultPoolMaxOpen
	}
	maxIdle := pool.MaxIdle
	if maxIdle <= 0 {
		maxIdle = defaultPoolMaxIdle
	}
	if maxIdle > maxOpen {
		// More idle than open is meaningless and database/sql rejects it.
		maxIdle = maxOpen
	}
	lifetime := pool.ConnMaxLifetime
	if lifetime <= 0 {
		lifetime = defaultPoolMaxLifetime
	}

	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(lifetime)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return db, nil
}
