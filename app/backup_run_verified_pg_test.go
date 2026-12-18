package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/backup"
	"github.com/cambrian-sh/core/internal/migrate"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENGINE-REQ-72: The engine shall back up its databases and local stores on
// a schedule that an operator sets, and shall verify each backup.
//
// Given a backup schedule of 02:00 daily
// When 02:00 passes
// Then a new backup exists and its verification passed
//
// Owner answer CAMBR-QN8: the host schedules (Task Scheduler, a systemd
// timer, cron; internal/backup/backup.go); the engine provides the job. The
// PRD text follows in an owner edit. So the test runs what the host's 02:00
// job runs: `orchestrator backup run --kind nightly`, then `backup verify`.
//
// Real path: the orchestrator's backup subcommand (runBackup, what
// `orchestrator backup` dispatches to) over a kernel bundle whose config names
// a real, migrated, seeded database; pg_dump from PATH or PG_TEST_CONTAINER.
//
// Scenario: ENGINE-REQ-72 Nightly backup is verified
func TestPg_TheNightlyBackupJobLeavesAVerifiedBackup(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set")
	}
	container := os.Getenv("PG_TEST_CONTAINER")
	if container == "" {
		if _, err := exec.LookPath("pg_dump"); err != nil {
			t.Skip("pg_dump not on PATH and PG_TEST_CONTAINER not set")
		}
	}
	ctx := context.Background()
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := pgscratch.UniqueDatabaseName("cambrian_req72")
	admin := func(sql string) {
		c := cc.Copy()
		c.Database = "postgres"
		conn, err := pgx.ConnectConfig(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	admin("CREATE DATABASE " + db)
	t.Cleanup(func() { admin("DROP DATABASE IF EXISTS " + db + " WITH (FORCE)") })
	c := cc.Copy()
	c.Database = db
	pc, _ := pgxpool.ParseConfig("")
	pc.ConnConfig = c
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := migrate.Migrate(ctx, pool, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE req72_rows AS SELECT g AS id FROM generate_series(1, 72) g`); err != nil {
		t.Fatal(err)
	}

	base := t.TempDir()
	for _, d := range []string{"configs", "data"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(map[string]any{
		"database": map[string]any{"host": cc.Host, "port": fmt.Sprint(cc.Port), "user": cc.User, "password": cc.Password, "dbname": db},
		"embedder": map[string]any{"dimensions": 8},
		"storage":  map[string]any{"data_dir": "data"},
		"backup":   map[string]any{"pg_container": container},
	})
	if err := os.WriteFile(filepath.Join(base, "configs", "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "data", "journal.db"), []byte("local store"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigStoreEnv, "")
	cli := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runBackup(ctx, append(args, "--dir", base), &out, &errb)
		return code, out.String() + errb.String()
	}

	// The host's 02:00 job.
	if code, out := cli("run", "--kind", "nightly"); code != 0 {
		t.Fatalf("backup run --kind nightly: code %d\n%s", code, out)
	}
	run, err := backup.Latest(filepath.Join(base, "backups"), "")
	if err != nil || !strings.HasSuffix(run, "-nightly") {
		t.Fatalf("no new nightly backup: %q %v", run, err)
	}
	m, err := backup.ReadManifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if m.Database != db || len(m.Files) == 0 {
		t.Fatalf("the backup holds neither the database nor the local stores: database %q, %d files", m.Database, len(m.Files))
	}
	if code, out := cli("verify", filepath.Base(run)); code != 0 || !strings.Contains(out, "verified") {
		t.Fatalf("the nightly backup did not verify: code %d\n%s", code, out)
	}
}
