package entitydocs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// table is one table of a unit, as the applied migrations left it.
type table struct {
	Name       string
	Model      string // the sqlc model, <import path>.<Type>; "" when none
	Columns    []column
	PrimaryKey []string
	Foreign    []foreignKey
}

type column struct {
	Name     string
	Type     string
	Nullable bool
	Length   int // 0 when the type has none
	Unique   bool
}

type foreignKey struct {
	Columns    []string
	References string
	Optional   bool
}

func (t table) column(name string) (column, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return column{}, false
}

// migrationName is the migrator's file name rule (db.Load): the files sort by
// name in version order.
var migrationName = regexp.MustCompile(`^V[0-9]{4}__[^/]+\.sql$`)

// unitTables applies the unit's migrations to an empty schema and reads its
// tables back, each named by its sqlc model.
func unitTables(ctx context.Context, dsn, root string, u Unit) ([]table, string, error) {
	if u.Name == "" || u.Schema == "" {
		return nil, "", fmt.Errorf("entitydocs: a unit needs a name and a schema directory: %+v", u)
	}
	if dsn == "" {
		return nil, "", fmt.Errorf("entitydocs: no DSN; pass pgtest.DSN(t)")
	}
	scripts, err := migrations(filepath.Join(root, u.Schema))
	if err != nil {
		return nil, "", err
	}
	models, pkg, err := sqlcModels(root, u.Schema)
	if err != nil {
		return nil, "", err
	}
	tables, err := applyAndRead(ctx, dsn, scripts)
	if err != nil {
		return nil, "", fmt.Errorf("entitydocs: unit %s: %w", u.Name, err)
	}
	for i := range tables {
		tables[i].Model = models.match(tables[i])
	}
	return tables, pkg, nil
}

type script struct{ name, sql string }

func migrations(dir string) ([]script, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("entitydocs: reading the migrations: %w", err)
	}
	var out []script
	for _, e := range entries {
		if e.IsDir() || !migrationName.MatchString(e.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("entitydocs: %w", err)
		}
		out = append(out, script{e.Name(), string(raw)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("entitydocs: %s holds no V<NNNN>__<name>.sql migration", dir)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func applyAndRead(ctx context.Context, dsn string, scripts []script) ([]table, error) {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // never fails: crypto/rand crashes the program instead
	schema := "entitydocs_" + hex.EncodeToString(b)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// pgx's error may quote the DSN; say only that it does not parse.
		return nil, fmt.Errorf("the DSN does not parse")
	}
	admin, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}
	defer admin.Close(context.WithoutCancel(ctx))
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		return nil, err
	}
	defer func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "drop schema "+schema+" cascade") }()

	cfg.RuntimeParams["search_path"] = schema
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	for _, s := range scripts {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return nil, err
		}
		// No arguments: the simple protocol runs every statement of the file.
		if _, err := tx.Exec(ctx, s.sql); err != nil {
			_ = tx.Rollback(ctx)
			return nil, fmt.Errorf("%s failed: %w", s.name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
	}
	return readTables(ctx, conn, schema)
}

// The reads below hand Query's rows to pgx.CollectRows, which reports a
// failed query, a failed scan and a broken connection alike.

func readTables(ctx context.Context, conn *pgx.Conn, schema string) ([]table, error) {
	type rel struct {
		oid  uint32
		name string
	}
	rows, _ := conn.Query(ctx, `
		select c.oid, c.relname from pg_class c join pg_namespace n on n.oid = c.relnamespace
		where n.nspname = $1 and c.relkind in ('r', 'p') and not c.relispartition
		order by c.relname`, schema)
	rels, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rel, error) {
		var r rel
		err := row.Scan(&r.oid, &r.name)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	var out []table
	for _, r := range rels {
		t, err := readTable(ctx, conn, r.oid, r.name)
		if err != nil {
			return nil, fmt.Errorf("reading table %s: %w", r.name, err)
		}
		out = append(out, t)
	}
	return out, nil
}

func readTable(ctx context.Context, conn *pgx.Conn, oid uint32, name string) (table, error) {
	t := table{Name: name}
	rows, _ := conn.Query(ctx, `
		select a.attname, t.typname, not a.attnotnull,
		       case when t.typname in ('varchar', 'bpchar') and a.atttypmod > 4 then a.atttypmod - 4 else 0 end
		from pg_attribute a join pg_type t on t.oid = a.atttypid
		where a.attrelid = $1 and a.attnum > 0 and not a.attisdropped
		order by a.attnum`, oid)
	columns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (column, error) {
		var c column
		var typ string
		err := row.Scan(&c.Name, &typ, &c.Nullable, &c.Length)
		c.Type = typeName(typ)
		return c, err
	})
	if err != nil {
		return t, err
	}
	t.Columns = columns

	// Primary and foreign keys, their columns in key order.
	type key struct {
		kind, ref string
		cols      []string
	}
	rows, _ = conn.Query(ctx, `
		select con.contype::text,
		       array(select a.attname::text from unnest(con.conkey) with ordinality k(n, i)
		             join pg_attribute a on a.attrelid = con.conrelid and a.attnum = k.n order by k.i),
		       coalesce(fc.relname::text, '')
		from pg_constraint con left join pg_class fc on fc.oid = con.confrelid
		where con.conrelid = $1 and con.contype in ('p', 'f')
		order by con.conname`, oid)
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (key, error) {
		var k key
		err := row.Scan(&k.kind, &k.cols, &k.ref)
		return k, err
	})
	if err != nil {
		return t, err
	}
	for _, k := range keys {
		if k.kind == "p" {
			t.PrimaryKey = k.cols
			continue
		}
		fk := foreignKey{Columns: k.cols, References: k.ref}
		for _, name := range k.cols {
			if c, ok := t.column(name); ok && c.Nullable {
				fk.Optional = true
			}
		}
		t.Foreign = append(t.Foreign, fk)
	}

	// A column is unique when a unique index (a constraint's or a plain one,
	// without a predicate or an expression) holds it alone.
	rows, _ = conn.Query(ctx, `
		select a.attname::text
		from pg_index i join pg_attribute a on a.attrelid = i.indrelid and a.attnum = i.indkey[0]
		where i.indrelid = $1 and i.indisunique and not i.indisprimary and i.indnatts = 1
		  and i.indpred is null and i.indexprs is null`, oid)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return t, err
	}
	unique := map[string]bool{}
	for _, n := range names {
		unique[n] = true
	}
	for i := range t.Columns {
		t.Columns[i].Unique = unique[t.Columns[i].Name]
	}
	return t, nil
}

// typeName is the SQL name of a Postgres type, one word as Mermaid needs it.
func typeName(typname string) string {
	if strings.HasPrefix(typname, "_") {
		return typeName(typname[1:]) + "[]"
	}
	switch typname {
	case "int2":
		return "smallint"
	case "int4":
		return "integer"
	case "int8":
		return "bigint"
	case "float4":
		return "real"
	case "float8":
		return "double"
	case "bool":
		return "boolean"
	case "bpchar":
		return "char"
	}
	return typname
}
