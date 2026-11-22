package pgscratch

import (
	"os"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/migrate"
)

var migrationFile = regexp.MustCompile(`^\d{4}_.+\.sql$`)

// Migrated brings PG_TEST_DSN itself to HEAD: one schema_migrations row per
// shipped migration file, and running the migrator again on it (what a copy's
// first Migrated in another test binary does) applies nothing.
//
// The core Postgres commit gate (.hq-gates/core-test-pg.sh) runs exactly this
// test against its template database, once per set of migrations, and then
// copies every package's database from that template (CREATE DATABASE ...
// TEMPLATE). The packages' own Migrated / Pool calls then find every
// migration applied and skip them (ENG-2650). Keep this test free of any
// other writes: whatever it leaves in the database lands in every copy.
func TestMigrated_BringsTheDatabaseToHead(t *testing.T) {
	dsn, dim := Migrated(t)
	entries, err := os.ReadDir(migrationsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, e := range entries {
		if migrationFile.MatchString(e.Name()) {
			files++
		}
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var applied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if files == 0 || applied != files {
		t.Fatalf("schema_migrations has %d rows, %d migration files ship", applied, files)
	}
	if err := migrate.Migrate(ctx, pool, dim); err != nil {
		t.Fatalf("migrating a database at HEAD again: %v", err)
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&after); err != nil || after != applied {
		t.Fatalf("schema_migrations rows after a second run = %d (%v), want %d", after, err, applied)
	}
}
