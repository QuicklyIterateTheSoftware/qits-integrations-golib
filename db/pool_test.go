package db

import (
	"context"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func openTest(t *testing.T) *Pool {
	t.Helper()
	pool, err := Open(context.Background(), testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testSchema creates a schema of its own for one test and drops it after.
func testSchema(t *testing.T, pool *Pool) string {
	t.Helper()
	schema := "golib_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := pool.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	return schema
}

func acquired(pool *Pool) int32 { return pool.Stat().AcquiredConns() }

func TestOpenFromEnv(t *testing.T) {
	t.Setenv("QITS_RESOURCE_DB_URL", DSN(t))
	t.Setenv("QITS_RESOURCE_DB_USERNAME", "")
	t.Setenv("QITS_RESOURCE_DB_PASSWORD", "")
	pool, err := OpenFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var one int
	if err := pool.QueryRow(context.Background(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("%d %v", one, err)
	}

	t.Setenv("QITS_RESOURCE_DB_URL", "")
	if _, err := OpenFromEnv(context.Background()); err == nil || !strings.Contains(err.Error(), "QITS_RESOURCE_DB_URL is not set") {
		t.Fatalf("no URL: %v", err)
	}
}

func TestOpenFails(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConns = 0
	if _, err := Open(context.Background(), cfg); err == nil {
		t.Fatal("a pool of no connections opened")
	}

	// A wrong password is not "not there yet": Open fails at once.
	cfg = testConfig(t)
	cfg.ConnConfig.Password = "wrong"
	start := time.Now()
	_, err := Open(context.Background(), cfg)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatalf("wrong password: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("a wrong password waited %v", time.Since(start))
	}
}

// A closed pool answers every call with an error, at once.
func TestClosedPoolFails(t *testing.T) {
	pool, err := Open(context.Background(), testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	ctx := context.Background()
	if err := pool.Ping(ctx); err == nil {
		t.Error("Ping")
	}
	if _, err := pool.Exec(ctx, "SELECT 1"); err == nil {
		t.Error("Exec")
	}
	if _, err := pool.Query(ctx, "SELECT 1"); err == nil {
		t.Error("Query")
	}
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err == nil {
		t.Error("QueryRow")
	}
	if _, err := pool.Begin(ctx); err == nil {
		t.Error("Begin")
	}
	if _, err := Migrate(ctx, pool, fstest.MapFS{}, MigrateOptions{}); err == nil {
		t.Error("Migrate")
	}
}

func TestQueryGivesTheConnectionBack(t *testing.T) {
	pool := openTest(t)
	ctx := context.Background()

	rows, err := pool.Query(ctx, "SELECT generate_series(1, 3)")
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		sum += n
	}
	if sum != 6 || rows.Err() != nil {
		t.Fatalf("sum %d, %v", sum, rows.Err())
	}
	if n := acquired(pool); n != 0 {
		t.Fatalf("%d connections still out after the last row", n)
	}
	rows.Close() // a second close is harmless
	if n := acquired(pool); n != 0 {
		t.Fatalf("%d connections out", n)
	}

	if _, err := pool.Query(ctx, "SELECT FROM"); err == nil {
		t.Fatal("bad SQL was accepted")
	}
	if n := acquired(pool); n != 0 {
		t.Fatalf("%d connections out after a failed query", n)
	}
}

func TestQueryRow(t *testing.T) {
	pool := openTest(t)
	ctx := context.Background()
	var n int
	if err := pool.QueryRow(ctx, "SELECT 1 WHERE false").Scan(&n); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("no row: %v", err)
	}
	var s []int
	if err := pool.QueryRow(ctx, "SELECT 'text'").Scan(&s); err == nil {
		t.Error("text scanned into []int")
	}
	var pgErr *pgconn.PgError
	if err := pool.QueryRow(ctx, "SELECT 1 / (random() * 0)::int").Scan(&n); !errors.As(err, &pgErr) || pgErr.Code != "22012" {
		t.Errorf("division by zero: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT 7").Scan(&n); err != nil || n != 7 {
		t.Errorf("%d %v", n, err)
	}
	if c := acquired(pool); c != 0 {
		t.Fatalf("%d connections out", c)
	}
}

// A door asks httpx.CallerGone about a failed query, so the cancellation must
// still be in the error (qits-4800).
func TestACancelledQuerySaysSo(t *testing.T) {
	pool := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := pool.Exec(ctx, "SELECT pg_sleep(30)"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled while it runs: %v", err)
	}
	if _, err := pool.Exec(ctx, "SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled before it starts: %v", err)
	}
}

func TestTransactions(t *testing.T) {
	pool := openTest(t)
	schema := testSchema(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "CREATE TABLE "+schema+".t (id int)"); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".t").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO "+schema+".t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Fatalf("a rolled back row is there: %d", n)
	}

	tx, err = pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO "+schema+".t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// A rollback after the commit, as a deferred one runs, gives nothing back twice.
	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("rollback after commit: %v", err)
	}
	if n := count(); n != 1 {
		t.Fatalf("committed rows: %d", n)
	}
	if c := acquired(pool); c != 0 {
		t.Fatalf("%d connections out", c)
	}

	if _, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: "bogus"}); err == nil {
		t.Fatal("a bogus isolation level was accepted")
	}
	if c := acquired(pool); c != 0 {
		t.Fatalf("%d connections out after a failed begin", c)
	}
}

func TestRetryRepeatsOnlyWhatIsNotThereYet(t *testing.T) {
	n := 0
	err := Retry(context.Background(), func(context.Context) error {
		n++
		if n < 2 {
			return &pgconn.PgError{Code: "08006"}
		}
		return nil
	})
	if err != nil || n != 2 {
		t.Fatalf("%v after %d runs", err, n)
	}
	n = 0
	err = Retry(context.Background(), func(context.Context) error {
		n++
		return &pgconn.PgError{Code: "23505"}
	})
	if err == nil || n != 1 {
		t.Fatalf("a unique violation was repeated: %v, %d runs", err, n)
	}
}

func TestWaitStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	start := time.Now()
	err := wait(ctx, time.Hour, time.Minute, func(context.Context) error {
		n++
		cancel()
		return &pgconn.PgError{Code: "57P03"}
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || n != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %d attempts and %v", err, n, time.Since(start))
	}
}

// A context that ends during a later attempt does not hide why the attempts
// before it failed. Its own error stays in the chain: httpx.CallerGone looks
// for it.
func TestWaitCutOffInALaterAttemptNamesTheFailureBefore(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := 0
	err := wait(ctx, time.Hour, time.Nanosecond, func(ctx context.Context) error {
		n++
		if n == 1 {
			return &pgconn.PgError{Code: "57P03"}
		}
		cancel()
		return ctx.Err()
	})
	var pgErr *pgconn.PgError
	if n != 2 || !errors.Is(err, context.Canceled) || !errors.As(err, &pgErr) || pgErr.Code != "57P03" {
		t.Fatalf("%v after %d attempts, want the context's error and 57P03", err, n)
	}
	if Retryable(err) {
		t.Fatalf("%v is retryable, though its context ended", err)
	}
}

// With no attempt before, there is nothing to add.
func TestWaitCutOffInTheFirstAttemptIsTheContextsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := wait(ctx, time.Hour, time.Nanosecond, func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	})
	if err != context.Canceled {
		t.Fatalf("%v, want the plain context error", err)
	}
}

func TestMigrateFailures(t *testing.T) {
	pool := openTest(t)
	ctx := context.Background()
	ok := fstest.MapFS{"V0001__a.sql": {Data: []byte("SELECT 1;")}}

	t.Run("a badly named file", func(t *testing.T) {
		if _, err := Migrate(ctx, pool, fstest.MapFS{"V1__a.sql": {}}, MigrateOptions{}); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("no schema for the history", func(t *testing.T) {
		_, err := Migrate(ctx, pool, ok, MigrateOptions{Schema: "golib_no_such_schema"})
		if err == nil || !strings.Contains(err.Error(), "db: history table") {
			t.Fatal(err)
		}
	})
	t.Run("a history table without sha256", func(t *testing.T) {
		schema := testSchema(t, pool)
		if _, err := pool.Exec(ctx, "CREATE TABLE "+schema+".schema_migrations (version bigint)"); err != nil {
			t.Fatal(err)
		}
		_, err := Migrate(ctx, pool, ok, MigrateOptions{Schema: schema})
		if err == nil || !strings.Contains(err.Error(), "db: read history") {
			t.Fatal(err)
		}
	})
	t.Run("a history version that is no number", func(t *testing.T) {
		schema := testSchema(t, pool)
		if _, err := pool.Exec(ctx, "CREATE TABLE "+schema+".schema_migrations (version text, sha256 text); INSERT INTO "+schema+".schema_migrations VALUES ('one', 'x')"); err != nil {
			t.Fatal(err)
		}
		_, err := Migrate(ctx, pool, ok, MigrateOptions{Schema: schema})
		if err == nil || !strings.Contains(err.Error(), "db: read history") {
			t.Fatal(err)
		}
	})
	t.Run("the history row is refused", func(t *testing.T) {
		schema := testSchema(t, pool)
		if _, err := pool.Exec(ctx, "CREATE TABLE "+schema+".schema_migrations (version bigint, name text, sha256 text, applied_at timestamptz, note text NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		fsys := fstest.MapFS{"V0001__a.sql": {Data: []byte("CREATE TABLE " + schema + ".a (id int);")}}
		_, err := Migrate(ctx, pool, fsys, MigrateOptions{Schema: schema})
		if err == nil || !strings.Contains(err.Error(), "V0001__a.sql: history row") {
			t.Fatal(err)
		}
		var exists bool
		_ = pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = $1 AND tablename = 'a')", schema).Scan(&exists)
		if exists {
			t.Fatal("the script's table survived its refused history row")
		}
	})
	t.Run("the commit fails", func(t *testing.T) {
		schema := testSchema(t, pool)
		// A deferred foreign key is checked only at commit.
		fsys := fstest.MapFS{"V0001__a.sql": {Data: []byte(
			"CREATE TABLE " + schema + ".p (id int PRIMARY KEY);" +
				"CREATE TABLE " + schema + ".c (p int REFERENCES " + schema + ".p DEFERRABLE INITIALLY DEFERRED);" +
				"INSERT INTO " + schema + ".c VALUES (1);")}}
		_, err := Migrate(ctx, pool, fsys, MigrateOptions{Schema: schema})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23503" || !strings.HasPrefix(err.Error(), "db: V0001__a.sql: ") {
			t.Fatal(err)
		}
		var applied int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".schema_migrations").Scan(&applied); err != nil || applied != 0 {
			t.Fatalf("history rows %d, %v", applied, err)
		}
	})
	t.Run("the lock is held elsewhere", func(t *testing.T) {
		schema := testSchema(t, pool)
		other := openTest(t)
		conn, err := other.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		// The same key Migrate takes for this table.
		key := "qits-migrate:" + pgx.Identifier{schema, DefaultTable}.Sanitize()
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(crc32.ChecksumIEEE([]byte(key)))); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, err = Migrate(short, pool, ok, MigrateOptions{Schema: schema})
		if err == nil || !strings.Contains(err.Error(), "db: migration lock") {
			t.Fatal(err)
		}
	})
}

func TestLoadReportsUnreadableFiles(t *testing.T) {
	if _, err := Load(os.DirFS(filepath.Join(t.TempDir(), "missing"))); err == nil || !strings.HasPrefix(err.Error(), "db: migrations: ") {
		t.Fatalf("missing folder: %v", err)
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "V0001__a.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(os.DirFS(dir)); err == nil || !strings.HasPrefix(err.Error(), "db: V0001__a.sql: ") {
		t.Fatalf("dangling file: %v", err)
	}
}

func TestRedactAnUnparsableURL(t *testing.T) {
	for _, raw := range []string{"jdbc:postgresql://u:secret@db:x%zz/x", "not a url"} {
		if got := Redact(raw); got != "(a database URL that does not parse)" {
			t.Errorf("Redact(%q) = %q", raw, got)
		}
	}
}
