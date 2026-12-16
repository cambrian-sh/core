package kernel

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/memory/vault"
)

// Scenario: ENGINE-REQ-28 Same file stored once, linked twice
// Given two runs that produce the same file content
// When both runs finish
// Then the vault holds one copy
// And the ledger of each run links to it
//
// Real path: the production ledger composition (NewLedgerStack: Postgres store,
// artifact vault, Recorder). Each run records its produced file as a
// kind=artifact entry, as UploadArtifact and the out/ collection do.
//
// Requires PG_TEST_DSN.
func TestPg_E2E_SameFileFromTwoRunsIsStoredOnceAndLinkedTwice(t *testing.T) {
	cfg := pgTestConfig(t)
	cfg.Execution.Ledger.Enabled = true
	ctx := context.Background()
	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatalf("NewPgVectorAdapter: %v", err)
	}
	t.Cleanup(vec.Close)
	pool := vec.Pool()
	vaultDir := t.TempDir()
	led := NewLedgerStack(ctx, cfg.Execution.Ledger, cfg.Execution.Content,
		LedgerStackDeps{Pool: pool, Bodies: vault.NewArtifactVault(vaultDir), Authorizer: domain.AllowAllAuthorizer{}})
	if led == nil {
		t.Fatal("ledger enabled but NewLedgerStack returned nil")
	}
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	convID := "req28-conv-" + stamp
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ledger_entries WHERE conversation_id = $1`, convID)
	})

	file := []byte("region,revenue\nnorth,1250.50\nsouth,980.00\n")
	runs := []string{"req28-run-a-" + stamp, "req28-run-b-" + stamp}
	ids := map[string]string{}
	for i, run := range runs {
		prov := domain.LedgerProvenance{ConversationID: convID, TurnID: "turn-" + run, RunID: run, StepIndex: 1, Owner: "alice"}
		e, err := led.Writer.Record(domain.WithLedgerProvenance(ctx, prov), domain.LedgerRecord{
			Kind: domain.LedgerArtifact, Provenance: prov, ToolName: "upload_artifact",
			Writer: domain.AgentPrincipal("analyst"), InstanceID: "inst-" + string(rune('a'+i)),
			ContentType: "text/csv", Body: file,
		})
		if err != nil {
			t.Fatalf("run %s: record its file: %v", run, err)
		}
		ids[run] = e.ID
	}

	// The vault holds one copy.
	files, err := os.ReadDir(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("vault holds %d files, want one copy of the shared content", len(files))
	}
	copyHash := files[0].Name()

	// The ledger of each run links to it.
	for _, run := range runs {
		var id, hash string
		if err := pool.QueryRow(ctx,
			`SELECT id, body_hash FROM ledger_entries WHERE run_id = $1 AND kind = $2`, run, string(domain.LedgerArtifact),
		).Scan(&id, &hash); err != nil {
			t.Fatalf("run %s: its ledger has no artifact entry: %v", run, err)
		}
		if id != ids[run] {
			t.Fatalf("run %s: artifact entry %s, recorded %s", run, id, ids[run])
		}
		if hash != copyHash {
			t.Fatalf("run %s: artifact entry links to %q, want the vault copy %q", run, hash, copyHash)
		}
	}
	if ids[runs[0]] == ids[runs[1]] {
		t.Fatal("the two runs share one ledger entry; each run must have its own link")
	}
}
