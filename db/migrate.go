package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// DefaultTable is the history table Migrate keeps.
const DefaultTable = "schema_migrations"

// Migration is one versioned script, V<4 digits>__<name>.sql.
type Migration struct {
	Version int64
	Name    string // the part after "__", without ".sql"
	File    string
	SQL     string
	SHA256  string // hex sha256 of the file
}

var (
	scriptName = regexp.MustCompile(`^V([0-9]{4})__([^/]+)\.sql$`)
	looksLike  = regexp.MustCompile(`^[VRU][0-9_.]*__`)
)

// Load reads the V<4 digits>__<name>.sql files at the root of fsys, sorted by
// version. The version is zero-padded to four digits, 0001 to 9999 (owner
// ruling), so the files also sort by name, the order sqlc reads them in;
// V0001 is version 1 in the history table. Other files are ignored. A file
// that looks like a migration but does not match (V1__x.sql, V00001__x.sql,
// V0000__x.sql, V1.1__x.sql, R__x.sql) is refused rather than skipped.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("db: migrations: %w", err)
	}
	var out []Migration
	seen := map[int64]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		m := scriptName.FindStringSubmatch(name)
		if m == nil || m[1] == "0000" {
			if m != nil || looksLike.MatchString(name) {
				return nil, fmt.Errorf("db: %s: a migration is named V<4 digits, 0001 to 9999>__<name>.sql, for example V0001__create_things.sql", name)
			}
			continue
		}
		version, _ := strconv.ParseInt(m[1], 10, 64)
		if other, dup := seen[version]; dup {
			return nil, fmt.Errorf("db: %s and %s have the same version %d", other, name, version)
		}
		seen[version] = name
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("db: %s: %w", name, err)
		}
		sum := sha256.Sum256(raw)
		out = append(out, Migration{Version: version, Name: m[2], File: name, SQL: string(raw), SHA256: hex.EncodeToString(sum[:])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// MigrateOptions tunes Migrate. The zero value keeps DefaultTable in the
// connection's current schema.
type MigrateOptions struct {
	Table  string
	Schema string
}

type applied struct {
	version int64
	sha256  string
}

// Migrate applies the pending migrations from fsys in version order, each in
// one transaction together with its history row, and returns how many it
// applied. It holds a postgres advisory lock for the whole run, so two
// replicas never migrate at once. It refuses to run when an applied file was
// changed (sha256), when an applied version below the newest file has no
// file, or when a new file's
// version is lower than the newest applied one. A failing script rolls back
// and leaves no history row.
func Migrate(ctx context.Context, p *Pool, fsys fs.FS, opts MigrateOptions) (int, error) {
	migrations, err := Load(fsys)
	if err != nil {
		return 0, err
	}
	table := opts.Table
	if table == "" {
		table = DefaultTable
	}
	ident := pgx.Identifier{table}
	if opts.Schema != "" {
		ident = pgx.Identifier{opts.Schema, table}
	}
	qt := ident.Sanitize()

	conn, err := p.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()

	lockKey := int64(crc32.ChecksumIEEE([]byte("qits-migrate:" + qt)))
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return 0, fmt.Errorf("db: migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", lockKey)
	}()

	if _, err := conn.Exec(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
	version BIGINT PRIMARY KEY,
	name TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`, qt)); err != nil {
		return 0, fmt.Errorf("db: history table: %w", err)
	}
	rows, err := conn.Query(ctx, fmt.Sprintf("SELECT version, sha256 FROM %s ORDER BY version", qt))
	if err != nil {
		return 0, fmt.Errorf("db: read history: %w", err)
	}
	history, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (applied, error) {
		var a applied
		err := r.Scan(&a.version, &a.sha256)
		return a, err
	})
	if err != nil {
		return 0, fmt.Errorf("db: read history: %w", err)
	}

	pending, err := plan(migrations, history)
	if err != nil {
		return 0, err
	}
	for _, m := range pending {
		if err := apply(ctx, conn.Conn(), qt, m); err != nil {
			return 0, err
		}
	}
	return len(pending), nil
}

// plan checks the history against the files and returns what to apply.
func plan(migrations []Migration, history []applied) ([]Migration, error) {
	done := map[int64]string{}
	newest := int64(-1)
	for _, h := range history {
		done[h.version] = h.sha256
		newest = max(newest, h.version)
	}
	files := map[int64]bool{}
	var pending []Migration
	for _, m := range migrations {
		files[m.Version] = true
		if sum, ok := done[m.Version]; ok {
			if sum != m.SHA256 {
				return nil, fmt.Errorf("db: %s was changed after it was applied; add a new file instead", m.File)
			}
			continue
		}
		if m.Version < newest {
			return nil, fmt.Errorf("db: %s is older than the newest applied version %d; give it a higher version", m.File, newest)
		}
		pending = append(pending, m)
	}
	// A version above every file was applied by a newer release of the
	// service (a rolling update): fine. A lower one without its file is not.
	if len(migrations) > 0 {
		latest := migrations[len(migrations)-1].Version
		for _, h := range history {
			if !files[h.version] && h.version < latest {
				return nil, fmt.Errorf("db: applied version %d has no file", h.version)
			}
		}
	}
	return pending, nil
}

func apply(ctx context.Context, conn *pgx.Conn, table string, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("db: %s: %w", m.File, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// No arguments, so pgx uses the simple protocol, which runs several
	// statements in one script.
	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("db: %s failed: %w", m.File, err)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (version, name, sha256) VALUES ($1, $2, $3)", table),
		m.Version, m.Name, m.SHA256); err != nil {
		return fmt.Errorf("db: %s: history row: %w", m.File, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: %s: %w", m.File, err)
	}
	return nil
}
