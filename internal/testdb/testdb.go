// Package testdb gives an integration criterion a scratch database of its
// own.
//
// The configuration lock is scoped to one database: the advisory lock lives
// in the database's session namespace, so two criteria that both need it
// fence each other out — one of them fails for a reason that has nothing to
// do with what it is testing. Deriving a private database per criterion
// keeps the suite honest whether it runs package by package or all at once.
//
// The derived database keeps the scratch prefix of the configured one, so
// the guards that only accept scratch databases still accept the result.
package testdb

import (
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// scratchPrefixes are the database-name prefixes this package accepts as a
// starting point. They mirror the guards in the repository's own criteria:
// a database outside this set is refused, never adopted.
var scratchPrefixes = []string{"w038_", "goacos_it_"}

// localHosts are the accepted hosts. A remote host is refused so that
// pointing a criterion at production needs a deliberate act.
var localHosts = map[string]bool{
	"127.0.0.1":            true,
	"localhost":            true,
	"host.docker.internal": true,
}

// FreshPostgres drops and recreates a scratch database derived from dsn and
// returns a DSN pointing at it.
//
// The configured DSN must address a loopback scratch database. The derived
// name is the configured name plus the suffix, so it stays inside the
// scratch family.
func FreshPostgres(t *testing.T, dsn, suffix string) string {
	t.Helper()
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		t.Fatal("GOACOS_TEST_PG_DSN is required: this criterion needs a scratch PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil || u == nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("GOACOS_TEST_PG_DSN is not a PostgreSQL URL")
	}
	if !localHosts[u.Hostname()] {
		t.Fatalf("GOACOS_TEST_PG_DSN points at %q: only loopback or host.docker.internal are allowed", u.Hostname())
	}
	base := strings.TrimPrefix(u.Path, "/")
	if base == "" {
		t.Fatal("GOACOS_TEST_PG_DSN does not name a database")
	}
	if !hasScratchPrefix(base) {
		t.Fatalf("GOACOS_TEST_PG_DSN names %q: only scratch databases are allowed", base)
	}
	name := base + "_" + suffix
	if !hasScratchPrefix(name) {
		t.Fatalf("the derived database %q left the scratch family", name)
	}

	db, err := sql.Open("postgres", serverDSN(dsn))
	if err != nil {
		t.Fatalf("open the PostgreSQL server: %v", err)
	}
	defer db.Close()
	// Terminate leftovers of the **derived** database only: DROP DATABASE
	// refuses to run while sessions are attached, and a previous run of this
	// criterion may have left some. The configured database is left alone —
	// another criterion may be using it right now.
	if _, err := db.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid<>pg_backend_pid()`, name); err != nil {
		t.Fatalf("terminate leftover sessions of %s: %v", name, err)
	}
	if _, err := db.Exec("DROP DATABASE IF EXISTS " + quoteIdent(name)); err != nil {
		t.Fatalf("drop the scratch database %s: %v", name, err)
	}
	if _, err := db.Exec("CREATE DATABASE " + quoteIdent(name)); err != nil {
		t.Fatalf("create the scratch database %s: %v", name, err)
	}
	t.Cleanup(func() {
		cleanup, err := sql.Open("postgres", serverDSN(dsn))
		if err != nil {
			return
		}
		defer cleanup.Close()
		_, _ = cleanup.Exec("DROP DATABASE IF EXISTS " + quoteIdent(name) + " WITH (FORCE)")
	})
	u.Path = "/" + name
	return u.String()
}

// SetPostgresEnv points the repository's own PostgreSQL criteria at a
// freshly derived scratch database for the duration of the test.
func SetPostgresEnv(t *testing.T, suffix string) string {
	t.Helper()
	dsn := FreshPostgres(t, os.Getenv("GOACOS_TEST_PG_DSN"), suffix)
	t.Setenv("GOACOS_TEST_PG_DSN", dsn)
	return dsn
}

func hasScratchPrefix(name string) bool {
	for _, prefix := range scratchPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// serverDSN addresses the server itself rather than one database.
func serverDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	u.Path = "/postgres"
	return u.String()
}

// quoteIdent quotes a PostgreSQL identifier.
//
// The name is derived from the configured DSN, but quoting is what makes an
// identifier safe to interpolate, and an interpolated identifier is only
// safe when it is quoted.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
