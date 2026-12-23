package backup_test

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// CAMBR-DF280: core CI ran the backup tests with the runner image's pg_dump 18
// against its pgvector:pg16 server. A version 18 dump holds
// `SET transaction_timeout`, which a 16 server refuses, so every restore failed
// far from the cause (CI run 50936773609). This test names the cause: the client
// tools the backup tests use must have the server's major version.
//
// The tools are found as the backup tests find them: inside PG_TEST_CONTAINER when
// it is set, else on PATH (newPgEnv).
func TestPg_BackupClientToolsHaveTheServerMajorVersion(t *testing.T) {
	e := newPgEnv(t)
	ctx := context.Background()
	c := e.admin.Copy()
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var num string
	if err := conn.QueryRow(ctx, `SHOW server_version_num`).Scan(&num); err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(num)
	if err != nil {
		t.Fatalf("server_version_num %q: %v", num, err)
	}
	server := n / 10000

	for _, tool := range []string{"pg_dump", "pg_restore"} {
		var cmd *exec.Cmd
		if e.pg.Container != "" {
			cmd = exec.CommandContext(ctx, "docker", "exec", e.pg.Container, tool, "--version")
		} else {
			cmd = exec.CommandContext(ctx, tool, "--version")
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s --version: %v", tool, err)
		}
		// "pg_dump (PostgreSQL) 16.13 (Debian 16.13-1.pgdg12+1)"
		f := strings.Fields(string(out))
		if len(f) < 3 {
			t.Fatalf("%s --version printed %q", tool, out)
		}
		client, err := strconv.Atoi(strings.SplitN(f[2], ".", 2)[0])
		if err != nil {
			t.Fatalf("%s --version printed %q: %v", tool, out, err)
		}
		if client != server {
			t.Errorf("%s is version %d but the server is version %d: a dump or restore across major versions fails "+
				"(a version 18 dump holds SET transaction_timeout, which 16 refuses). Install postgresql-client-%d.",
				tool, client, server, server)
		}
	}
}
