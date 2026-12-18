package backup_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/migrate"
)

// ENGINE-REQ-73: A migration marked destructive shall not run on a database
// with data unless a verified backup newer than the start exists.
//
// Given a pending migration marked cambrian:destructive and a database with rows
// When the kernel starts without a fresh verified backup
// Then the migration does not run and the kernel says why
//
// Real path: the kernel's boot opens its database through
// postgres.NewPgVectorAdapter with auto-migrate on. The pre-migration
// snapshot cannot be taken (its pg_dump container does not exist), so no
// fresh backup exists. 0045_delete_neural_traces is the destructive
// migration made pending again.
//
// Scenario: ENGINE-REQ-73 Destructive migration needs a snapshot
func TestPg_KernelStartRefusesADestructiveMigrationWithoutASnapshot(t *testing.T) {
	ctx := context.Background()
	e := newPgEnv(t)
	live := e.prefix + "_req73"
	e.createDB(t, live)
	pool := e.pool(t, live)
	if err := migrate.Migrate(ctx, pool, e2eDim); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE req73_rows (id int PRIMARY KEY); INSERT INTO req73_rows SELECT generate_series(1, 10)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = 45`); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Database.Host, cfg.Database.Port = e.pg.Host, e.pg.Port
	cfg.Database.User, cfg.Database.Password, cfg.Database.DBName = e.pg.User, e.pg.Password, live
	cfg.Embedder.Dimensions = e2eDim
	cfg.Storage.AutoMigrate = true
	work := t.TempDir()
	cfg.Backup.Dir = filepath.Join(work, "backups")
	cfg.Backup.KeyDir = filepath.Join(work, "keys")
	cfg.Backup.PGContainer = e.prefix + "-no-such-container"

	adapter, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err == nil {
		adapter.Close()
		t.Fatal("the kernel started and ran a destructive migration with no fresh backup")
	}
	if !errors.Is(err, migrate.ErrSnapshotRequired) || !strings.Contains(err.Error(), "0045_delete_neural_traces") {
		t.Fatalf("the kernel did not say why it refused: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 45`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the destructive migration ran")
	}
}
