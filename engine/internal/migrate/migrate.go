// Package migrate applies numbered SQL files to Postgres and records each one.
//
// Every applied file is saved in the schema_migrations table with its version,
// name, SHA-256 checksum, full SQL text, time applied and how long it took.
// On every start:
//   - files already in the table are checked: if a file's checksum changed, Run fails;
//   - new files are applied in version order, each in its own transaction.
//
// It is like Django's migrate + django_migrations table, but the SQL is written by hand.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Migration is one SQL file.
type Migration struct {
	Version  int64  // 1 for 0001_create_streams.sql
	Name     string // "create_streams"
	SQL      string
	Checksum string // hex SHA-256 of SQL
}

// Applied is one row of schema_migrations.
type Applied struct {
	Version   int64
	Name      string
	Checksum  string
	AppliedAt time.Time
}

// File names must look like 0001_create_streams.sql.
var fileName = regexp.MustCompile(`^(\d+)_([a-z0-9_]+)\.sql$`)

// lockID is an arbitrary constant: only one engine-agent migrates at a time.
const lockID = 7_100_001

const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version     bigint      PRIMARY KEY,
	name        text        NOT NULL,
	checksum    text        NOT NULL,
	sql         text        NOT NULL,
	applied_at  timestamptz NOT NULL DEFAULT now(),
	duration_ms integer     NOT NULL
)`

// Load reads every *.sql file in fsys and returns them sorted by version.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}

	var out []Migration
	seen := map[int64]string{}
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".sql" {
			continue
		}
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration %q: name must look like 0001_some_name.sql", e.Name())
		}
		version, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || version <= 0 {
			return nil, fmt.Errorf("migration %q: version must be a positive number", e.Name())
		}
		if other, ok := seen[version]; ok {
			return nil, fmt.Errorf("migrations %q and %q have the same version %d", other, e.Name(), version)
		}
		seen[version] = e.Name()

		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		out = append(out, Migration{
			Version:  version,
			Name:     m[2],
			SQL:      string(body),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Pending compares the files with what the database already applied.
// It returns the files still to apply, or an error if an applied file was
// changed or deleted.
func Pending(files []Migration, applied []Applied) ([]Migration, error) {
	byVersion := map[int64]Migration{}
	for _, f := range files {
		byVersion[f.Version] = f
	}

	done := map[int64]bool{}
	for _, a := range applied {
		f, ok := byVersion[a.Version]
		if !ok {
			return nil, fmt.Errorf("migration %d_%s is applied in the database but its file is missing", a.Version, a.Name)
		}
		if f.Checksum != a.Checksum {
			return nil, fmt.Errorf("migration %d_%s was changed after it was applied; add a new migration instead of editing it", a.Version, a.Name)
		}
		done[a.Version] = true
	}

	var pending []Migration
	for _, f := range files {
		if !done[f.Version] {
			pending = append(pending, f)
		}
	}
	return pending, nil
}

// Run applies every new migration in fsys to the database.
func Run(ctx context.Context, db *pgxpool.Pool, fsys fs.FS) error {
	files, err := Load(fsys)
	if err != nil {
		return err
	}

	// One connection for the whole run, so the advisory lock stays held.
	conn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		return fmt.Errorf("lock migrations: %w", err)
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID) //nolint:errcheck

	if _, err := conn.Exec(ctx, createTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied, err := History(ctx, db)
	if err != nil {
		return err
	}
	pending, err := Pending(files, applied)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		slog.Info("database schema up to date", "version", latest(applied))
		return nil
	}

	for _, m := range pending {
		start := time.Now()

		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %d_%s failed: %w", m.Version, m.Name, err)
		}
		ms := time.Since(start).Milliseconds()
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (version, name, checksum, sql, duration_ms) VALUES ($1, $2, $3, $4, $5)`,
			m.Version, m.Name, m.Checksum, m.SQL, ms,
		); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %d_%s: %w", m.Version, m.Name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %d_%s: %w", m.Version, m.Name, err)
		}

		slog.Info("migration applied", "version", m.Version, "name", m.Name, "ms", ms)
	}
	return nil
}

// History returns the applied migrations, oldest first.
func History(ctx context.Context, db *pgxpool.Pool) ([]Applied, error) {
	rows, err := db.Query(ctx, `SELECT version, name, checksum, applied_at FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Applied
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum, &a.AppliedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func latest(applied []Applied) int64 {
	if len(applied) == 0 {
		return 0
	}
	return applied[len(applied)-1].Version
}
