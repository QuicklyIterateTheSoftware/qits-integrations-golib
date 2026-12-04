package db

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestConnString(t *testing.T) {
	cases := []struct{ in, user, pass, want string }{
		{"jdbc:postgresql://dev-qits-postgres:5432/qits_githost", "githost", "p@ss:w/rd",
			"postgres://githost:p%40ss%3Aw%2Frd@dev-qits-postgres:5432/qits_githost"},
		{"jdbc:postgresql://db:5432/x?currentSchema=app&ApplicationName=demo&sslmode=require", "u", "",
			"postgres://u@db:5432/x?application_name=demo&search_path=app&sslmode=require"},
		{"jdbc:postgresql://db/x?ssl=true", "", "", "postgres://db/x?sslmode=verify-full"},
		{"jdbc:postgresql://db/x?user=a&password=b", "", "", "postgres://a:b@db/x"},
		{"postgres://a@db/x", "", "", "postgres://a@db/x"},
	}
	for _, c := range cases {
		got, err := ConnString(c.in, c.user, c.pass)
		if err != nil || got != c.want {
			t.Errorf("ConnString(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"jdbc:mysql://db/x", "jdbc:postgresql:///x", "jdbc:postgresql://db/x?prepareThreshold=0"} {
		if _, err := ConnString(bad, "", ""); err == nil {
			t.Errorf("ConnString(%q) accepted", bad)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("QITS_RESOURCE_DB_URL", "jdbc:postgresql://db:5433/qits_x")
	t.Setenv("QITS_RESOURCE_DB_USERNAME", "x")
	t.Setenv("QITS_RESOURCE_DB_PASSWORD", "y")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	cc := cfg.ConnConfig
	if cc.Host != "db" || cc.Port != 5433 || cc.Database != "qits_x" || cc.User != "x" || cc.Password != "y" {
		t.Fatalf("%+v", cc)
	}
}

func TestRetryable(t *testing.T) {
	yes := []error{
		&pgconn.PgError{Code: "08006"},
		&pgconn.PgError{Code: "57P03"},
		&net.OpError{Op: "dial", Err: errors.New("connection refused")},
	}
	no := []error{
		nil,
		&pgconn.PgError{Code: "28P01"}, // wrong password
		&pgconn.PgError{Code: "42P01"}, // undefined table
		context.Canceled,
		errors.New("something else"),
	}
	for _, e := range yes {
		if !Retryable(e) {
			t.Errorf("Retryable(%v) = false", e)
		}
	}
	for _, e := range no {
		if Retryable(e) {
			t.Errorf("Retryable(%v) = true", e)
		}
	}
}

func TestWaitHoldsUntilTheDatabaseIsBack(t *testing.T) {
	n := 0
	err := wait(context.Background(), time.Second, time.Millisecond, func(context.Context) error {
		n++
		if n < 4 {
			return &pgconn.PgError{Code: "57P03"}
		}
		return nil
	})
	if err != nil || n != 4 {
		t.Fatalf("err %v after %d attempts", err, n)
	}
	n = 0
	err = wait(context.Background(), time.Second, time.Millisecond, func(context.Context) error {
		n++
		return &pgconn.PgError{Code: "28P01"}
	})
	if err == nil || n != 1 {
		t.Fatalf("a wrong password was retried: %d attempts", n)
	}
	start := time.Now()
	err = wait(context.Background(), 50*time.Millisecond, 10*time.Millisecond, func(context.Context) error {
		return &pgconn.PgError{Code: "08001"}
	})
	if err == nil || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("patience did not end: %v after %v", err, time.Since(start))
	}
}

// The expected values were computed with Flyway 11.7.2's ChecksumCalculator.
// V1 has a byte order mark, CRLF, CR and LF line breaks and non-ASCII text.
func TestChecksumMatchesFlyway(t *testing.T) {
	migrations, err := Load(os.DirFS("testdata/flyway"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int32{"V1__a.sql": 311126466, "V2__b.sql": 1693853988}
	for _, m := range migrations {
		if m.Checksum != want[m.Script] {
			t.Errorf("%s: checksum %d, Flyway says %d", m.Script, m.Checksum, want[m.Script])
		}
	}
}

func TestLoadOrdersVersionsNumerically(t *testing.T) {
	fsys := fstest.MapFS{
		"V10__ten.sql":        {Data: []byte("SELECT 10;")},
		"V2__two.sql":         {Data: []byte("SELECT 2;")},
		"V2_1__two_point.sql": {Data: []byte("SELECT 21;")},
		"README.md":           {Data: []byte("not a migration")},
	}
	ms, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range ms {
		got = append(got, m.Version+"/"+m.Description)
	}
	if strings.Join(got, ",") != "2/two,2.1/two point,10/ten" {
		t.Fatalf("order: %v", got)
	}
	if _, err := Load(fstest.MapFS{"R__view.sql": {Data: []byte("x")}}); err == nil {
		t.Fatal("a repeatable script was accepted")
	}
	if _, err := Load(fstest.MapFS{"V1__a.sql": {}, "V1.0__b.sql": {}}); err == nil {
		t.Fatal("two scripts with one version were accepted")
	}
}

func ptr[T any](v T) *T { return &v }

func TestPlan(t *testing.T) {
	ms, _ := Load(fstest.MapFS{
		"V1__a.sql": {Data: []byte("a")},
		"V2__b.sql": {Data: []byte("b")},
		"V3__c.sql": {Data: []byte("c")},
	})
	ok := func(v string, sum int32) historyRow {
		return historyRow{version: ptr(v), kind: "SQL", checksum: ptr(sum), success: true}
	}
	pending, rank, err := plan(ms, []historyRow{
		{rank: 1, version: nil, kind: "SCHEMA", success: true}, // Flyway's schema creation row
		withRank(ok("1", ms[0].Checksum), 2),
	})
	if err != nil || len(pending) != 2 || rank != 2 {
		t.Fatalf("pending %d, rank %d, %v", len(pending), rank, err)
	}

	if _, _, err := plan(ms, []historyRow{ok("1", 42)}); err == nil {
		t.Fatal("a changed script was accepted")
	}
	if _, _, err := plan(ms, []historyRow{ok("1", ms[0].Checksum), ok("3", ms[2].Checksum)}); err == nil {
		t.Fatal("an out-of-order script was accepted")
	}
	failed := ok("2", ms[1].Checksum)
	failed.success = false
	if _, _, err := plan(ms, []historyRow{failed}); err == nil {
		t.Fatal("a failed migration was ignored")
	}
	if _, _, err := plan(ms[1:], []historyRow{ok("1", ms[0].Checksum)}); err == nil {
		t.Fatal("an applied version without a script was accepted")
	}
	// A version newer than every script is someone else's future: fine.
	if p, _, err := plan(ms, []historyRow{ok("1", ms[0].Checksum), ok("2", ms[1].Checksum), ok("3", ms[2].Checksum), ok("4", 1)}); err != nil || len(p) != 0 {
		t.Fatalf("future version: %v, %d pending", err, len(p))
	}
	// Everything up to a baseline counts as applied.
	base := historyRow{version: ptr("2"), kind: "BASELINE", success: true}
	if p, _, err := plan(ms, []historyRow{base}); err != nil || len(p) != 1 || p[0].Version != "3" {
		t.Fatalf("baseline: %v, %+v", err, p)
	}
}

func withRank(h historyRow, rank int) historyRow { h.rank = rank; return h }

func TestErrorsNeverShowThePassword(t *testing.T) {
	const secret = "Sup3rS3cret"
	bad := []string{
		"jdbc:mysql://u:" + secret + "@db/x",
		"jdbc:postgresql://u:" + secret + "@db:99999999/x%zz",
		"jdbc:postgresql://u:" + secret + "@/x",
		"jdbc:postgresql://db/x?password=" + secret + "&prepareThreshold=0",
		"jdbc:postgresql://db/x?" + secret,
		"jdbc:postgresql://u:" + secret + "@db/x?sslpassword=" + secret + "&bogus=1",
		"postgres://u:" + secret + "@db:notaport/x",
	}
	for _, raw := range bad {
		_, err := ConnString(raw, "", "")
		if err == nil {
			t.Errorf("accepted %q", raw)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("ConnString error shows the password: %v", err)
		}
		t.Setenv("QITS_RESOURCE_DB_URL", raw)
		t.Setenv("QITS_RESOURCE_DB_PASSWORD", secret)
		if _, err := ConfigFromEnv(); err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("ConfigFromEnv error shows the password: %v", err)
		}
	}
	// A URL that parses here but that pgx refuses (a bad port) goes through
	// pgx's ParseConfig: its error must not show the password either.
	t.Setenv("QITS_RESOURCE_DB_URL", "jdbc:postgresql://db:70000/x")
	t.Setenv("QITS_RESOURCE_DB_USERNAME", "u")
	t.Setenv("QITS_RESOURCE_DB_PASSWORD", secret)
	if _, err := ConfigFromEnv(); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("ConfigFromEnv: %v", err)
	}
}

func TestRedact(t *testing.T) {
	got := Redact("jdbc:postgresql://u:pw@db:5432/x?password=pw&sslkey=/k&sslpassword=pw&sslmode=require")
	if strings.Contains(got, "pw") || strings.Contains(got, "/k") || !strings.HasPrefix(got, "jdbc:postgresql://db:5432/x?") || !strings.Contains(got, "sslmode=require") {
		t.Fatalf("Redact = %s", got)
	}
}
