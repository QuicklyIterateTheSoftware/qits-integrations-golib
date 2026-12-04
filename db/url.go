// Package db connects to the service's postgres patiently and migrates it.
//
// The platform restarts its own postgres, and a restart drops every
// connection. Pool holds a request that needs a new connection until postgres
// is back, for up to 15 seconds, the way qits-db-core's PatientPgDriver does
// for the Java services. Only "the database is not there yet" is waited out:
// SQLState class 08 (connection exception), 57P03 (starting up) and a refused
// or dropped network connection. A wrong password or a bad query fails at once.
//
// Migrate applies V<4 digits>__<name>.sql files (V0001__x.sql) in order and records them in
// its own history table, schema_migrations. A Go service always starts with
// a fresh database of its own; it never takes over a Java service's.
package db

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// jdbcParams maps the pgjdbc URL parameters this package understands to
// libpq names. Any other parameter is refused rather than silently dropped.
var jdbcParams = map[string]string{
	"sslmode":         "sslmode",
	"sslrootcert":     "sslrootcert",
	"sslcert":         "sslcert",
	"sslkey":          "sslkey",
	"currentSchema":   "search_path",
	"ApplicationName": "application_name",
	"applicationName": "application_name",
	"connectTimeout":  "connect_timeout",
	"options":         "options",
}

// ConnString turns a pgjdbc URL (jdbc:postgresql://host:port/db?params) and a
// user and password into a postgres:// connection string pgx reads. A plain
// postgres:// or postgresql:// URL is also accepted; user and password, when
// not empty, replace the ones it has.
func ConnString(jdbcURL, user, password string) (string, error) {
	// Errors never repeat the URL: it may hold a password. They name the
	// part that is wrong, and at most the scheme, host and database.
	raw := strings.TrimSpace(jdbcURL)
	raw = strings.TrimPrefix(raw, "jdbc:")
	if !strings.HasPrefix(raw, "postgresql://") && !strings.HasPrefix(raw, "postgres://") {
		return "", errors.New("db: the database URL does not start with jdbc:postgresql:// or postgres://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error repeats the whole input; drop it.
		return "", errors.New("db: the database URL does not parse")
	}
	if u.Host == "" {
		return "", errors.New("db: the database URL names no host")
	}
	in := u.Query()
	out := url.Values{}
	for key, values := range in {
		value := values[len(values)-1]
		switch {
		case key == "user":
			if user == "" {
				user = value
			}
		case key == "password":
			if password == "" {
				password = value
			}
		case key == "ssl":
			// pgjdbc: ssl=true means verify-full unless sslmode says otherwise.
			if value == "true" && in.Get("sslmode") == "" {
				out.Set("sslmode", "verify-full")
			}
		case jdbcParams[key] != "":
			out.Set(jdbcParams[key], value)
		default:
			return "", fmt.Errorf("db: the database URL parameter %s is not supported", paramName(key, strings.Contains(u.RawQuery, url.QueryEscape(key)+"=")))
		}
	}
	switch {
	case user != "" && password != "":
		u.User = url.UserPassword(user, password)
	case user != "":
		u.User = url.User(user)
	}
	u.Scheme = "postgres"
	u.RawQuery = out.Encode()
	return u.String(), nil
}

// ConfigFromEnv reads the deployer's QITS_RESOURCE_DB_URL, _USERNAME and
// _PASSWORD into a pool configuration.
func ConfigFromEnv() (*pgxpool.Config, error) {
	return ConfigFromPrefix("QITS_RESOURCE_DB")
}

// ConfigFromPrefix reads <prefix>_URL, <prefix>_USERNAME and <prefix>_PASSWORD,
// for a service with a second database.
func ConfigFromPrefix(prefix string) (*pgxpool.Config, error) {
	raw := os.Getenv(prefix + "_URL")
	if raw == "" {
		return nil, fmt.Errorf("db: %s_URL is not set", prefix)
	}
	conn, err := ConnString(raw, os.Getenv(prefix+"_USERNAME"), os.Getenv(prefix+"_PASSWORD"))
	if err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(conn)
	if err != nil {
		// pgx redacts the password itself; say only which URL, redacted.
		return nil, fmt.Errorf("db: %s_URL (%s) is not usable", prefix, Redact(raw))
	}
	return cfg, nil
}

var plainName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,39}$`)

// paramName quotes a parameter name for an error, unless it has no "=" or
// does not look like a name: then it could be a value, a password even.
func paramName(key string, hasValue bool) string {
	if !hasValue || secretParams[strings.ToLower(key)] || !plainName.MatchString(key) {
		return "(not shown)"
	}
	return fmt.Sprintf("%q", key)
}

// secretParams are URL parameters that are never printed.
var secretParams = map[string]bool{"password": true, "sslpassword": true, "sslkey": true}

// Redact returns a database URL safe to print: no user information and no
// password, sslpassword or sslkey parameter. A URL that does not parse is
// replaced entirely.
func Redact(raw string) string {
	prefix := ""
	if strings.HasPrefix(raw, "jdbc:") {
		prefix, raw = "jdbc:", strings.TrimPrefix(raw, "jdbc:")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "(a database URL that does not parse)"
	}
	u.User = nil
	q := u.Query()
	for key := range q {
		if secretParams[strings.ToLower(key)] {
			q.Set(key, "redacted")
		}
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return prefix + u.String()
}
