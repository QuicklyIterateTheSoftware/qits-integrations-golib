package db

import (
	"context"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests need a real postgres. Set QITS_TEST_DATABASE_URL to a
// postgres:// or jdbc:postgresql:// URL of a database the test may write to;
// without it they are skipped.
func testConfig(t *testing.T) *pgxpool.Config {
	t.Helper()
	raw := os.Getenv("QITS_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("QITS_TEST_DATABASE_URL is not set")
	}
	conn, err := ConnString(raw, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(conn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMigrateAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := "golib_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")

	v1 := fstest.MapFS{
		"V1__create_things.sql": {Data: []byte("CREATE TABLE " + schema + ".things (id int PRIMARY KEY);\nINSERT INTO " + schema + ".things VALUES (1);")},
		"V2__more.sql":          {Data: []byte("INSERT INTO " + schema + ".things VALUES (2);")},
	}
	opts := MigrateOptions{Schema: schema}

	// Three replicas start at once: each script runs once.
	var wg sync.WaitGroup
	counts := make([]int, 3)
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func() { defer wg.Done(); counts[i], errs[i] = Migrate(ctx, pool, v1, opts) }()
	}
	wg.Wait()
	total := 0
	for i := range 3 {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		total += counts[i]
	}
	if total != 2 {
		t.Fatalf("applied %d scripts in all, want 2", total)
	}

	var things int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".things").Scan(&things); err != nil || things != 2 {
		t.Fatalf("things = %d, %v", things, err)
	}
	var version, description, script string
	var checksum int32
	err = pool.QueryRow(ctx, "SELECT version, description, script, checksum FROM "+schema+".flyway_schema_history WHERE installed_rank = 1").
		Scan(&version, &description, &script, &checksum)
	if err != nil || version != "1" || description != "create things" || script != "V1__create_things.sql" || checksum != Checksum(v1["V1__create_things.sql"].Data) {
		t.Fatalf("history row: %s %q %s %d %v", version, description, script, checksum, err)
	}

	// A third script applies alone.
	v1["V3__third.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO " + schema + ".things VALUES (3);")}
	if n, err := Migrate(ctx, pool, v1, opts); err != nil || n != 1 {
		t.Fatalf("V3: %d, %v", n, err)
	}
	// A changed script is refused.
	v1["V2__more.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO " + schema + ".things VALUES (22);")}
	if _, err := Migrate(ctx, pool, v1, opts); err == nil {
		t.Fatal("a changed script was accepted")
	}
	// A failing script leaves nothing behind: its transaction rolls back.
	bad := fstest.MapFS{"V9__broken.sql": {Data: []byte("CREATE TABLE " + schema + ".half (id int); SELECT * FROM nowhere;")}}
	for k, v := range v1 {
		bad[k] = v
	}
	bad["V2__more.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO " + schema + ".things VALUES (2);")}
	if _, err := Migrate(ctx, pool, bad, opts); err == nil {
		t.Fatal("a broken script succeeded")
	}
	var half bool
	_ = pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = $1 AND tablename = 'half')", schema).Scan(&half)
	if half {
		t.Fatal("the broken script's table survived")
	}
}

// TestPatienceThroughAnOutage points the pool at a port where nothing listens
// yet, and opens a proxy to postgres there a second later: the query waits
// and succeeds.
func TestPatienceThroughAnOutage(t *testing.T) {
	cfg := testConfig(t)
	target := net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port)))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr)
	l.Close() // "postgres is down": the port refuses

	cfg.ConnConfig.Host = "127.0.0.1"
	cfg.ConnConfig.Port = uint16(addr.Port)
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.TLSConfig = nil // the proxy speaks plain TCP
	cfg.ConnConfig.ConnectTimeout = time.Second
	inner, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	pool := &Pool{Pool: inner}
	defer pool.Close()

	go func() {
		time.Sleep(time.Second)
		proxy, err := net.Listen("tcp", addr.String())
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { proxy.Close() })
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.Dial("tcp", target)
				if err != nil {
					c.Close()
					return
				}
				go func() { _, _ = io.Copy(up, c); up.Close() }()
				_, _ = io.Copy(c, up)
				c.Close()
			}()
		}
	}()

	start := time.Now()
	var one int
	if err := pool.QueryRow(context.Background(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("query through the outage: %v", err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Fatalf("answered after %v, before the database was back", waited)
	}
}
