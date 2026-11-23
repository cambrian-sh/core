package app

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/memory/vault"
	"github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

type citeObserver struct {
	mu   sync.Mutex
	seen []domain.LedgerEntry
}

func (c *citeObserver) ObserveLedgerCitations(_ context.Context, e domain.LedgerEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, e)
}

type citeObsPlugin struct {
	name string
	obs  domain.LedgerCitationObserver
}

func (p *citeObsPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *citeObsPlugin) Register(r *Registry) error {
	r.AddLedgerCitationObserver(p.obs)
	return nil
}

// ADR-0165 D5 (ENG-2382): plugin-registered ledger citation observers reach
// Options, fanned out with a directly-set one; none registered stays nil.
func TestLedgerCitationObserver_ReachesOptionsAndFansOut(t *testing.T) {
	direct, a := &citeObserver{}, &citeObserver{}
	composed, err := applyPlugins(Options{LedgerCitationObserver: direct, Plugins: []Plugin{&citeObsPlugin{name: "datasets", obs: a}}})
	if err != nil {
		t.Fatal(err)
	}
	if composed.opts.LedgerCitationObserver == nil {
		t.Fatal("registered observers never reached Options")
	}
	composed.opts.LedgerCitationObserver.ObserveLedgerCitations(context.Background(), domain.LedgerEntry{ID: "led_x"})
	if len(direct.seen) != 1 || len(a.seen) != 1 {
		t.Fatalf("direct %d, plugin %d, want 1 each", len(direct.seen), len(a.seen))
	}
	none, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if none.opts.LedgerCitationObserver != nil {
		t.Fatal("OSS default must be nil")
	}
}

// End to end through the kernel's own ledger composition (wireLedger over
// Postgres): an entry the ledger writer records with read citations reaches
// the observer after it is stored; one without citations does not. Needs a
// migrated, disposable Postgres (PG_TEST_DSN).
func TestPg_LedgerCitationObserverHearsTheKernelWriter(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set")
	}
	pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ledger_entries WHERE run_id = 'cite-obs-e2e'`)
	}
	clean()
	t.Cleanup(clean)
	exec := config.ExecutionConfig{Ledger: config.LedgerConfig{Enabled: true}}
	obs := &citeObserver{}
	srv := &network.Server{Authz: domain.AllowAllAuthorizer{}, ExecCfg: exec}
	if sw := wireLedger(ctx, exec.Ledger, exec.Content, exec.Datasets, pool, vault.NewArtifactVault(filepath.Join(t.TempDir(), "vault")), nil,
		domain.AllowAllAuthorizer{}, false, srv, network.NewTurnDelegations(), nil, nil, obs); sw == nil {
		t.Fatal("the run ledger did not come up")
	}
	prov := domain.LedgerProvenance{RunID: "cite-obs-e2e", StepIndex: 0}
	cite := domain.LedgerReadCitation{Read: domain.CitedReadGetObject, Namespace: "ns", At: time.Now().UTC(), View: domain.ObjectViewObserved,
		EntityIDs: []string{"machine/M1"}}
	e, err := srv.Ledger.Writer.Record(ctx, domain.LedgerRecord{Kind: domain.LedgerToolResult, Provenance: prov, ToolName: "get_object",
		ArgsJSON: []byte(`{"id":"machine/M1"}`), Writer: domain.AgentPrincipal("analyst"), Citations: []domain.LedgerReadCitation{cite},
		ContentType: "application/json", Body: []byte(`{"temp":61}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Ledger.Writer.Record(ctx, domain.LedgerRecord{Kind: domain.LedgerToolResult, Provenance: prov, ToolName: "calc",
		ArgsJSON: []byte(`{"x":1}`), Writer: domain.AgentPrincipal("analyst"), ContentType: "text/plain", Body: []byte("1")}); err != nil {
		t.Fatal(err)
	}
	if len(obs.seen) != 1 || obs.seen[0].ID != e.ID || len(obs.seen[0].Citations) != 1 || obs.seen[0].Writer != "agent:analyst" {
		t.Fatalf("observer heard %+v", obs.seen)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries WHERE id = $1 AND citations IS NOT NULL`, e.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the observed entry is not stored with its citations: %d %v", n, err)
	}
}
