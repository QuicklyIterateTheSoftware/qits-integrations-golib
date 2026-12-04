package db

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DefaultTable is Flyway's history table name.
const DefaultTable = "flyway_schema_history"

// Migration is one versioned script.
type Migration struct {
	Version     string // "1", "1.2"
	Description string // underscores become spaces, as in Flyway
	Script      string // the file name
	SQL         string
	Checksum    int32 // Flyway's CRC32 over the lines
	parts       []*big.Int
}

var scriptName = regexp.MustCompile(`^V([0-9]+(?:[._][0-9]+)*)__(.+)\.sql$`)

var undoScript = regexp.MustCompile(`^U[0-9]`)

// Load reads the V<version>__<description>.sql files at the root of fsys.
// Other files are ignored; a repeatable (R__) or undo (U) script is refused,
// because this migrator does not run them.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("db: migrations: %w", err)
	}
	var out []Migration
	seen := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		if strings.HasPrefix(name, "R__") || undoScript.MatchString(name) {
			return nil, fmt.Errorf("db: %s: only versioned (V) migrations are supported", name)
		}
		m := scriptName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("db: %s: %w", name, err)
		}
		version := strings.ReplaceAll(m[1], "_", ".")
		mig := Migration{
			Version:     version,
			Description: strings.ReplaceAll(m[2], "_", " "),
			Script:      name,
			SQL:         string(raw),
			Checksum:    Checksum(raw),
			parts:       versionParts(version),
		}
		if other, dup := seen[mig.key()]; dup {
			return nil, fmt.Errorf("db: %s and %s have the same version %s", other, name, version)
		}
		seen[mig.key()] = name
		out = append(out, mig)
	}
	sort.Slice(out, func(i, j int) bool { return compareVersions(out[i].parts, out[j].parts) < 0 })
	return out, nil
}

// key normalises a version for comparison, so 1.0 and 1 are one version, as in Flyway.
func (m Migration) key() string { return normalise(m.parts) }

func normalise(parts []*big.Int) string {
	end := len(parts)
	for end > 1 && parts[end-1].Sign() == 0 {
		end--
	}
	s := make([]string, end)
	for i := range s {
		s[i] = parts[i].String()
	}
	return strings.Join(s, ".")
}

func versionParts(v string) []*big.Int {
	var parts []*big.Int
	for _, p := range strings.Split(v, ".") {
		n, _ := new(big.Int).SetString(p, 10)
		parts = append(parts, n)
	}
	return parts
}

func compareVersions(a, b []*big.Int) int {
	for i := 0; i < max(len(a), len(b)); i++ {
		x, y := big.NewInt(0), big.NewInt(0)
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := x.Cmp(y); c != 0 {
			return c
		}
	}
	return 0
}

// Checksum is Flyway's checksum of a script: a CRC32 over its lines without
// their line breaks, after a leading byte order mark is removed.
func Checksum(script []byte) int32 {
	script = bytes.TrimPrefix(script, []byte{0xEF, 0xBB, 0xBF})
	crc := crc32.NewIEEE()
	sc := bufio.NewScanner(bytes.NewReader(script))
	sc.Buffer(make([]byte, 0, 64*1024), len(script)+1)
	sc.Split(scanLines)
	for sc.Scan() {
		crc.Write(sc.Bytes())
	}
	return int32(crc.Sum32())
}

// scanLines splits like Java's BufferedReader.readLine: at \n, \r or \r\n.
func scanLines(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\r' {
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if !atEOF {
				return 0, nil, nil // need more data to know if \n follows
			}
		}
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// MigrateOptions tunes Migrate. The zero value uses Flyway's table in the
// connection's current schema.
type MigrateOptions struct {
	// Table is the history table; DefaultTable when empty.
	Table string
	// Schema holds the table; the current schema when empty.
	Schema string
}

type historyRow struct {
	rank        int
	version     *string
	description string
	kind        string
	checksum    *int32
	success     bool
}

// Migrate applies the pending migrations from fsys, each in its own
// transaction together with its history row. It holds a postgres advisory
// lock, so several replicas starting at once apply each script once. It
// refuses to run when an applied script was changed, when a failed
// migration is recorded, or when a new script is older than the newest
// applied one. It returns the number of scripts applied.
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
	installed_rank INT NOT NULL PRIMARY KEY,
	version VARCHAR(50),
	description VARCHAR(200) NOT NULL,
	type VARCHAR(20) NOT NULL,
	script VARCHAR(1000) NOT NULL,
	checksum INTEGER,
	installed_by VARCHAR(100) NOT NULL,
	installed_on TIMESTAMP NOT NULL DEFAULT now(),
	execution_time INTEGER NOT NULL,
	success BOOLEAN NOT NULL)`, qt)); err != nil {
		return 0, fmt.Errorf("db: history table: %w", err)
	}

	rows, err := conn.Query(ctx, fmt.Sprintf(
		"SELECT installed_rank, version, description, type, checksum, success FROM %s ORDER BY installed_rank", qt))
	if err != nil {
		return 0, fmt.Errorf("db: read history: %w", err)
	}
	history, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (historyRow, error) {
		var h historyRow
		err := r.Scan(&h.rank, &h.version, &h.description, &h.kind, &h.checksum, &h.success)
		return h, err
	})
	if err != nil {
		return 0, fmt.Errorf("db: read history: %w", err)
	}

	pending, rank, err := plan(migrations, history)
	if err != nil {
		return 0, err
	}
	for _, m := range pending {
		rank++
		if err := apply(ctx, conn.Conn(), qt, rank, m); err != nil {
			return 0, err
		}
	}
	return len(pending), nil
}

// plan checks the history against the scripts and returns what to apply and
// the highest installed_rank.
func plan(migrations []Migration, history []historyRow) ([]Migration, int, error) {
	rank := 0
	applied := map[string]historyRow{}
	var newest, baseline []*big.Int
	for _, h := range history {
		rank = max(rank, h.rank)
		if !h.success {
			v := "(none)"
			if h.version != nil {
				v = *h.version
			}
			return nil, 0, fmt.Errorf("db: migration %s (%s) is recorded as failed; repair the database and its history row by hand", v, h.description)
		}
		if h.version == nil {
			continue
		}
		parts := versionParts(*h.version)
		if h.kind == "BASELINE" {
			baseline = parts
		}
		applied[normalise(parts)] = h
		if newest == nil || compareVersions(parts, newest) > 0 {
			newest = parts
		}
	}

	local := map[string]bool{}
	var pending []Migration
	for _, m := range migrations {
		local[m.key()] = true
		if h, ok := applied[m.key()]; ok {
			if h.kind != "BASELINE" && h.checksum != nil && *h.checksum != m.Checksum {
				return nil, 0, fmt.Errorf("db: %s was changed after it was applied (checksum %d, recorded %d); add a new script instead", m.Script, m.Checksum, *h.checksum)
			}
			continue
		}
		if baseline != nil && compareVersions(m.parts, baseline) <= 0 {
			continue
		}
		if newest != nil && compareVersions(m.parts, newest) < 0 {
			return nil, 0, fmt.Errorf("db: %s is older than the newest applied version %s; give it a higher version", m.Script, normalise(newest))
		}
		pending = append(pending, m)
	}
	if len(migrations) > 0 {
		latest := migrations[len(migrations)-1].parts
		for key, h := range applied {
			if h.kind == "BASELINE" || local[key] {
				continue
			}
			if compareVersions(versionParts(key), latest) <= 0 {
				return nil, 0, fmt.Errorf("db: applied migration %s (%s) has no script", *h.version, h.description)
			}
		}
	}
	return pending, rank, nil
}

func apply(ctx context.Context, conn *pgx.Conn, table string, rank int, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("db: %s: %w", m.Script, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	start := time.Now()
	// No arguments, so pgx sends it with the simple protocol, which runs
	// several statements in one script.
	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("db: %s failed: %w", m.Script, err)
	}
	elapsed := int(time.Since(start).Milliseconds())
	if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s
	(installed_rank, version, description, type, script, checksum, installed_by, execution_time, success)
	VALUES ($1, $2, $3, 'SQL', $4, $5, current_user, $6, true)`, table),
		rank, m.Version, m.Description, m.Script, m.Checksum, elapsed); err != nil {
		return fmt.Errorf("db: %s: history row: %w", m.Script, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: %s: %w", m.Script, err)
	}
	return nil
}
