// Package pgscratch gives a Postgres integration test its own schema on the shared
// PG_TEST_DSN database, so the test can start from empty tables without touching the
// migrated ones every other test needs (T-20261114-postgres-adapter-tests-drop-migrated-tables).
//
// Tests used to reset their fixture with `DROP TABLE conversations`, `TRUNCATE
// ontology_declarations` and the like. On a database provisioned by `orchestrator
// migrate up` those are migrated tables: a DROP left every later test in the same run
// without its table, and a TRUNCATE wiped rows a test running beside it had just
// written. The pattern that fixed ENG-890 (chunks_for_entities_pg_test.go) is
// generalised here: a scratch schema, first on every pooled connection's search_path,
// so the code under test resolves its unqualified table names to scratch tables.
//
// Two shapes:
//   - Isolated (Options.Shadow false): search_path is the scratch schema alone. The
//     test sees only what it creates there (Options.Migrations or its own DDL); use it
//     for a store whose tables are self-contained.
//   - Shadowing (Options.Shadow true): search_path is "<scratch>, public". The tables
//     created in the scratch schema shadow the migrated ones of the same name; every
//     other table still resolves to the migrated public one. Use it when only some
//     tables must start empty (e.g. the global, append-only ontology_declarations).
//
// The schema is dropped before use (a crashed earlier run cannot leak into this one)
// and again on cleanup. Schema names are fixed per call site, not random, so that a
// leftover is overwritten rather than accumulated; give each call site its own name.
package pgscratch

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Options configures one scratch schema.
type Options struct {
	// Shadow keeps public on the search_path after the scratch schema (see the package
	// comment). False isolates the test in the scratch schema alone.
	Shadow bool
	// Migrations are files in internal/migrate/migrations (e.g. "0002_conversations.sql")
	// applied, in order, into the scratch schema. The REAL files are read on purpose, so
	// the scratch tables cannot drift from the DDL that ships (ADR-0064).
	Migrations []string
	// AsyncCommit sets synchronous_commit=off on every pooled connection: a commit
	// returns before its WAL reaches disk. Visibility and ordering are unchanged (a
	// committed row is seen by every later statement, clock_timestamp() after a commit
	// still follows it); only crash durability is given up, which a disposable test
	// database never needs. On the Docker test container one commit costs ~8.8 ms with
	// it on and ~0.1 ms off (pgbench, ENG-2444), so a test that writes thousands of
	// rows one commit at a time (the ADR-0161 as-of histories) spends most of its time
	// waiting for fsync without it.
	AsyncCommit bool
	// MaxConns caps the pool (0 = pgxpool's default, max(4, NumCPU)). Tests that run
	// in parallel, each with its own pool, cap theirs so the shared test server's
	// max_connections is not spent by one package.
	MaxConns int32
}

var validSchema = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)

// Pool returns a pool on PG_TEST_DSN whose every connection resolves unqualified names in
// the scratch schema first, after migrating the database to HEAD (EnsureMigrated). It
// skips the test when PG_TEST_DSN is unset (the message keeps
// "PG_TEST_DSN not set": CI's Postgres gate fails the job on it). The pool is closed and
// the schema dropped on cleanup.
func Pool(t testing.TB, schema string, opt Options) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	if !validSchema.MatchString(schema) {
		t.Fatalf("pgscratch: schema %q must match %s", schema, validSchema)
	}
	// The test's own context (AGENTS.md §2.7): cancelled when the test ends, so a hung
	// statement cannot outlive it. Cleanup work below runs after that cancellation and
	// therefore uses context.WithoutCancel(ctx).
	ctx := t.Context()
	// A shadowing schema resolves every table it does not create to the migrated public
	// one, so the database is brought to HEAD first (and refused unless disposable) —
	// the test never depends on an earlier `migrate up` (ENG-2100).
	if _, err := EnsureMigrated(ctx, dsn); err != nil {
		t.Fatalf("pgscratch: %v", err)
	}
	ident := pgx.Identifier{schema}.Sanitize()

	// Reset with a plain connection first: the pool's AfterConnect sets a search_path
	// naming the schema, which must exist by then.
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("pgscratch: connect: %v", err)
	}
	// Test helper: the schema name passed validSchema and pgx.Identifier.Sanitize quotes it
	// (CAMBR-TK308).
	// nosemgrep: go.lang.security.audit.sqli.pgx-sqli.pgx-sqli
	_, err = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE; CREATE SCHEMA "+ident)
	_ = admin.Close(ctx) // best-effort: the reset already succeeded or failed
	if err != nil {
		t.Fatalf("pgscratch: reset schema %s: %v", schema, err)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgscratch: parse PG_TEST_DSN: %v", err)
	}
	searchPath := ident
	if opt.Shadow {
		searchPath += ", public"
	}
	// search_path is per session, so it is set on every new connection, not once.
	if opt.MaxConns > 0 {
		cfg.MaxConns = opt.MaxConns
	}
	session := "SET search_path TO " + searchPath
	if opt.AsyncCommit {
		session += "; SET synchronous_commit TO off"
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, session)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pgscratch: pool: %v", err)
	}
	// Registered before pool.Close so it runs after it (LIFO) on a fresh connection.
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx) // t.Context() is already cancelled when cleanups run
		c, err := pgx.Connect(cctx, dsn)
		if err != nil {
			t.Logf("pgscratch: drop schema %s: %v", schema, err)
			return
		}
		defer func() { _ = c.Close(cctx) }() // best-effort close
		// Test helper: the schema name passed validSchema and pgx.Identifier.Sanitize quotes it
		// (CAMBR-TK308).
		// nosemgrep: go.lang.security.audit.sqli.pgx-sqli.pgx-sqli
		if _, err := c.Exec(cctx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE"); err != nil {
			t.Logf("pgscratch: drop schema %s: %v", schema, err)
		}
	})
	t.Cleanup(pool.Close)

	created := map[string]bool{} // tables this scratch schema created so far
	for _, name := range withFollowUps(opt.Migrations) {
		ddl, err := os.ReadFile(filepath.Join(migrationsDir(t), name))
		if err != nil {
			t.Fatalf("pgscratch: read migration %s: %v", name, err)
		}
		sql := string(ddl)
		if opt.Shadow {
			sql = withoutPublicAlters(sql, created)
		}
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("pgscratch: apply migration %s into %s: %v", name, schema, err)
		}
	}
	return pool, ctx
}

// followUps are the later migrations that alter a table an earlier one creates.
// A scratch table is built from the real files so it cannot drift from what
// ships (ADR-0064); a test that lists the creating migration gets these too,
// in this order, so its scratch table has every column the code reads.
// TestFollowUpsCoverEveryLaterAlter keeps the list complete.
var followUps = map[string][]string{
	// ADR-0172 D11 (ENG-2559): the pack@version provenance column.
	"0040_ontology_declarations.sql": {"0089_ontology_declaration_pack.sql"},
	// ENG-3462: the draft check findings column.
	"0041_ontology_drafts.sql": {"0096_ontology_draft_checks.sql"},
}

// withFollowUps is names with each one's followUps appended once, after the
// last listed name (they are later migrations, so they apply after the list).
func withFollowUps(names []string) []string {
	out := append([]string(nil), names...)
	seen := map[string]bool{}
	for _, n := range names {
		seen[n] = true
	}
	for _, n := range names {
		for _, f := range followUps[n] {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// migrationsDir locates internal/migrate/migrations from this source file, so callers in
// any package can name migrations without a relative path of their own.
func migrationsDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("pgscratch: cannot locate the migrations directory")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "migrate", "migrations")
}

// withoutPublicAlters drops a shadowed migration's single-line ALTER TABLE
// statements on tables neither the migration nor an earlier one applied into
// the same scratch schema creates (created, which it extends). Those tables
// resolve to public (search_path "<scratch>, public"), which is already
// migrated to HEAD, so the statement can only be a no-op there — yet even
// ALTER TABLE … ADD COLUMN IF NOT EXISTS takes an ACCESS EXCLUSIVE lock on
// the public table. Taken table by table while parallel tests read those
// tables in repeatable-read transactions, it deadlocked them (the as-of
// suites in internal/objects/asofpg, ENG-2603's commit gate).
func withoutPublicAlters(ddl string, created map[string]bool) string {
	lines := strings.Split(ddl, "\n")
	for _, l := range lines {
		f := strings.Fields(strings.ToUpper(strings.TrimSpace(l)))
		if len(f) >= 3 && f[0] == "CREATE" && f[1] == "TABLE" {
			name := f[2]
			if len(f) >= 6 && f[2] == "IF" && f[3] == "NOT" && f[4] == "EXISTS" {
				name = f[5]
			}
			created[strings.TrimSuffix(name, "(")] = true
		}
	}
	out := lines[:0:0]
	for _, l := range lines {
		f := strings.Fields(strings.ToUpper(strings.TrimSpace(l)))
		if len(f) >= 3 && f[0] == "ALTER" && f[1] == "TABLE" && strings.HasSuffix(strings.TrimSpace(l), ";") && !created[f[2]] {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}
