package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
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

func TestLoadOrdersVersionsNumerically(t *testing.T) {
	fsys := fstest.MapFS{
		"V0010__ten.sql":   {Data: []byte("SELECT 10;")},
		"V0002__two.sql":   {Data: []byte("SELECT 2;")},
		"V0003__three.sql": {Data: []byte("SELECT 3;")},
		"README.md":        {Data: []byte("not a migration")},
		"seed_data.sql":    {Data: []byte("not a migration either")},
	}
	ms, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range ms {
		got = append(got, fmt.Sprintf("%d/%s", m.Version, m.Name))
	}
	if strings.Join(got, ",") != "2/two,3/three,10/ten" {
		t.Fatalf("order: %v", got)
	}
	if ms[0].Version != 2 || ms[2].Version != 10 {
		t.Fatalf("versions: %d, %d", ms[0].Version, ms[2].Version)
	}
	if ms[0].SHA256 != sha("SELECT 2;") {
		t.Fatalf("sha256 = %s", ms[0].SHA256)
	}
	for _, bad := range []string{"V1__x.sql", "V01__x.sql", "V001__x.sql", "V00001__x.sql", "V0000__x.sql", "V1.1__x.sql", "V0001_1__x.sql", "R__view.sql", "U0001__undo.sql"} {
		_, err := Load(fstest.MapFS{bad: {Data: []byte("x")}})
		if err == nil {
			t.Errorf("%s was accepted", bad)
		} else if !strings.Contains(err.Error(), "V<4 digits, 0001 to 9999>__<name>.sql") {
			t.Errorf("%s: the error does not name the expected form: %v", bad, err)
		} else if !strings.Contains(err.Error(), "V<4 digits, 0001 to 9999>__<name>.sql") {
			t.Errorf("%s: the error does not name the expected form: %v", bad, err)
		}
	}
	if _, err := Load(fstest.MapFS{"V0001__a.sql": {}, "V0001__b.sql": {}}); err == nil {
		t.Fatal("two files with one version were accepted")
	}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPlan(t *testing.T) {
	ms, _ := Load(fstest.MapFS{
		"V0001__a.sql": {Data: []byte("a")},
		"V0002__b.sql": {Data: []byte("b")},
		"V0003__c.sql": {Data: []byte("c")},
	})
	ok := func(v int64) applied { return applied{version: v, sha256: ms[v-1].SHA256} }

	pending, err := plan(ms, []applied{ok(1)})
	if err != nil || len(pending) != 2 || pending[0].Version != 2 {
		t.Fatalf("pending %+v, %v", pending, err)
	}
	if _, err := plan(ms, []applied{{version: 1, sha256: sha("changed")}}); err == nil {
		t.Fatal("a changed file was accepted")
	}
	if _, err := plan(ms, []applied{ok(1), ok(3)}); err == nil {
		t.Fatal("a file older than the newest applied version was accepted")
	}
	if _, err := plan(ms[1:], []applied{ok(1), ok(2)}); err == nil {
		t.Fatal("an applied version without a file was accepted")
	}
	// A newer release of the service already applied version 4: fine.
	if p, err := plan(ms, []applied{ok(1), ok(2), ok(3), {version: 4, sha256: sha("d")}}); err != nil || len(p) != 0 {
		t.Fatalf("future version: %v, %d pending", err, len(p))
	}
}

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
