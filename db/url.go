// Package db connects to the service's postgres patiently and migrates it.
//
// The platform restarts its own postgres, and a restart drops every
// connection. Pool holds a request that needs a new connection until postgres
// is back, for up to 15 seconds, the way qits-db-core's PatientPgDriver does
// for the Java services. Only "the database is not there yet" is waited out:
// SQLState class 08 (connection exception), 57P03 (starting up) and a refused
// or dropped network connection. A wrong password or a bad query fails at once.
//
// Migrate applies Flyway-named scripts (V<version>__<description>.sql) and
// records them in a Flyway-compatible history table, so a Go service can
// take over a database a Java service migrated.
package db

import (
	"fmt"
	"net/url"
	"os"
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
	raw := strings.TrimSpace(jdbcURL)
	raw = strings.TrimPrefix(raw, "jdbc:")
	if !strings.HasPrefix(raw, "postgresql://") && !strings.HasPrefix(raw, "postgres://") {
		return "", fmt.Errorf("db: %q is not a jdbc:postgresql:// or postgres:// URL", jdbcURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("db: %q does not parse: %w", jdbcURL, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("db: %q names no host", jdbcURL)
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
			return "", fmt.Errorf("db: the URL parameter %q is not supported", key)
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
	return pgxpool.ParseConfig(conn)
}
