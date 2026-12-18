package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/internal/backup"
	"github.com/cambrian-sh/core/internal/migrate"
)

// ENGINE-REQ-74: A restore drill shall restore the latest backup into a
// scratch database and report success or the first failure.
//
// Given a verified backup
// When the operator runs backup drill
// Then a scratch database is restored and the drill reports success
//
// Real path: backup.Run and backup.Verify make the verified backup with
// pg_dump; backup.Drill is what `orchestrator backup drill` runs
// (app/backup_cli.go). The drill's scratch database is dropped afterwards.
//
// Scenario: ENGINE-REQ-74 Drill passes
func TestPg_DrillRestoresTheVerifiedBackupIntoAScratchDatabase(t *testing.T) {
	ctx := context.Background()
	e := newPgEnv(t)
	live := e.prefix + "_req74"
	e.createDB(t, live)
	pool := e.pool(t, live)
	if err := migrate.Migrate(ctx, pool, e2eDim); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE req74_rows (id int PRIMARY KEY, body text); INSERT INTO req74_rows SELECT g, 'row ' || g FROM generate_series(1, 200) g`); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	pg := e.pg.WithDB(live)
	dir, _, err := backup.Run(ctx, backup.Options{Root: filepath.Join(work, "backups"), KeyRoot: filepath.Join(work, "keys"),
		Kind: backup.KindManual, PG: pg})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if _, err := backup.Verify(ctx, dir, &pg); err != nil {
		t.Fatalf("the backup is not verified: %v", err)
	}
	latest, err := backup.Latest(filepath.Join(work, "backups"), backup.KindManual)
	if err != nil || filepath.Clean(latest) != filepath.Clean(dir) {
		t.Fatalf("latest backup = %q, %v; want %q", latest, err, dir)
	}

	scratch := e.prefix + "_req74_drill"
	e.ownDB(t, scratch)
	res, err := backup.Drill(ctx, latest, pg, scratch, backup.RestoreOptions{Live: live}, false)
	if err != nil {
		t.Fatalf("the drill failed: %v", err)
	}
	if len(res.Mismatches) != 0 || res.Rows < 200 {
		t.Fatalf("the drill did not report success: mismatches %v, rows %d", res.Mismatches, res.Rows)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_database WHERE datname = $1`, scratch).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the drill left its scratch database behind (%d, %v)", n, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the drill removed the backup: %v", err)
	}
}
