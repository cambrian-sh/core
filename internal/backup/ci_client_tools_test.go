package backup_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// CAMBR-DF293: core CI installed postgresql-client-16 from the runner's Ubuntu
// archive for the backup tests (CAMBR-DF280). ubuntu-latest moved to Ubuntu
// 26.04, whose archive has no postgresql-client-16, so the install failed and
// every Postgres step was skipped (CI run 51596311593).
//
// The backup tests run pg_dump and pg_restore inside PG_TEST_CONTAINER when it
// is set (newPgEnv, internal/backup/pg.go), and the tools in the postgres
// service image have the server's own version. So the Postgres test step must
// pass the service container's ID, and no step may take the client tools from
// the runner's package archive.
func TestCI_BackupTestsTakeTheClientToolsFromTheServiceContainer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	ci := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var pgStep string
	for _, step := range strings.Split(ci, "\n      - name:") {
		for _, line := range strings.Split(step, "\n") {
			l := strings.TrimSpace(line)
			// Only run and install lines count: comments name the old package.
			if strings.HasPrefix(l, "#") {
				continue
			}
			if strings.Contains(l, "apt-get install") && strings.Contains(l, "postgresql-client") {
				t.Errorf("a CI step installs the PostgreSQL client from the runner's archive (%q); the runner's Ubuntu decides whether it exists", l)
			}
			if l == "make test-pg" {
				pgStep = step
			}
		}
	}
	if pgStep == "" {
		t.Fatal("no CI step runs `make test-pg`")
	}
	if !strings.Contains(pgStep, "PG_TEST_CONTAINER: ${{ job.services.postgres.id }}\n") {
		t.Error("the CI step that runs `make test-pg` does not set PG_TEST_CONTAINER to the postgres service container's ID, so the backup tests take pg_dump and pg_restore from the runner image")
	}
}
