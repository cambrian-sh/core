package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/memory/vault"
	"github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// objectReadTool is a published get_object over the kernel's object read seam
// (Substrate.ObjectsSeam, the KernelServices.Objects premium's published
// get_object reads through), as the calling principal on ctx.
type objectReadTool struct {
	objects domain.Objects
	ns      string
}

func (o objectReadTool) Invoke(ctx context.Context, args json.RawMessage) (domain.PublishedToolResult, error) {
	var req struct {
		EntityID string `json:"entity_id"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return domain.PublishedToolResult{}, err
	}
	v, err := o.objects.GetObject(ctx, domain.PrincipalFromContext(ctx), o.ns, req.EntityID)
	if err != nil {
		return domain.PublishedToolResult{}, err
	}
	return domain.PublishedToolResult{Text: "found", Structured: map[string]any{"entity_id": v.EntityID}}, nil
}

// freeLoopbackPort asks the OS for a port and releases it for the endpoint.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// ENG-2714 end to end through the kernel's own wiring: the MCP endpoint as
// startMCPEndpoint builds it, the run ledger as wireLedger composes it over
// Postgres and late-binds it (the endpoint serves before the tool plane builds
// the ledger), a real object read through the kernel seam. An external agent's
// get_object over the endpoint is stored on the ledger with its read citations
// and its MCP principal as writer, and the ledger's citation observer — the
// seam premium's exposure watch listens on, which turns such an entry naming a
// held-back object into a substrate_read exposure (premium
// TestPg_ExposureLedgerThroughThePlugin) — hears it. Needs PG_TEST_DSN.
func TestPg_MCPEndpointObjectReadReachesTheCitationObserver(t *testing.T) {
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
	const ns, kind, client = "mcp-ledger-e2e", "mcpledmach", "exposure-bot"
	writer := "agent:mcp:" + client
	clean := func() {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM ledger_entries WHERE writer = $1`,
		} {
			_, _ = pool.Exec(bg, q, writer) // test-only cleanup of the test's own rows
		}
		for _, q := range []string{
			`DELETE FROM observations WHERE namespace_id = $1`, `DELETE FROM entities WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`, `DELETE FROM objects_` + kind + ` WHERE namespace_id = $1`,
		} {
			_, _ = pool.Exec(bg, q, ns) // test-only cleanup of the test's own namespace
		}
	}
	clean()
	t.Cleanup(clean)

	onto, err := LoadOntology(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{
		{Kind: kind, Table: true, Predicates: map[string]domain.ValueSpec{"temp": {Type: "number"}}},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := NewSubstrate(pool, onto.Live, onto.Live)
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	entity := kind + "/M0"
	ev := domain.EvidenceID("ev_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(ns+"-0")).String())
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		VALUES (evidence_id_key($1),$2,'scada',$1,'sha256:test','{}','{}',$3) ON CONFLICT DO NOTHING`, string(ev), ns, at.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Events.RecordObservation(ctx, domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: "temp",
		OccurredAt: at.UTC(), EvidenceID: ev, SourceRef: ns + "-0",
		Value: domain.StatementValue{Type: "number", Number: 61, Predicate: "temp"}}); err != nil {
		t.Fatal(err)
	}

	// The endpoint starts first, holding the late-bound ledger, as in boot.
	withSecretStore(t, &memSecrets{m: map[string]string{"mcp:client:" + client: "token-e2e"}})
	cfg := mcpCfg("127.0.0.1", false, freeLoopbackPort(t))
	cfg.Server.MCP.Clients = []string{client}
	holder := &runLedgerHolder{}
	surface := domain.PublishedToolSurface{{Owner: "test", Handler: objectReadTool{objects: sub.ObjectsSeam(nil), ns: ns},
		Tool: domain.PublishedTool{Name: "get_object", InputSchema: []byte(`{"type":"object"}`),
			Effects: []domain.ToolEffect{domain.EffectRead}, ReadOnly: true}}}
	srv, err := startMCPEndpoint(cfg, surface, nil, nil, nil, holder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	exec := config.ExecutionConfig{Ledger: config.LedgerConfig{Enabled: true}}
	obs := &citeObserver{}
	kernel := &network.Server{Authz: domain.AllowAllAuthorizer{}, ExecCfg: exec}
	if sw := wireLedger(ctx, exec.Ledger, exec.Content, exec.Datasets, pool, vault.NewArtifactVault(filepath.Join(t.TempDir(), "vault")), nil,
		domain.AllowAllAuthorizer{}, false, kernel, network.NewTurnDelegations(), nil, nil, obs); sw == nil {
		t.Fatal("the run ledger did not come up")
	}
	holder.bind(kernel.Ledger.Writer)

	mcpClient := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "external-agent", Version: "1.0.0"}, nil)
	session, err := mcpClient.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:             fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.MCP.Port),
		HTTPClient:           &http.Client{Transport: bearerTransport{token: "token-e2e"}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	res, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "get_object", Arguments: map[string]any{"entity_id": entity}})
	if err != nil || res.IsError {
		t.Fatalf("get_object over the endpoint: %v %+v", err, res)
	}

	obs.mu.Lock()
	seen := append([]domain.LedgerEntry(nil), obs.seen...)
	obs.mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("observer heard %d entries, want 1: %+v", len(seen), seen)
	}
	e := seen[0]
	if e.Writer != writer || e.ToolName != "get_object" || len(e.Citations) != 1 || e.Surface != domain.LedgerSurfaceMCP {
		t.Fatalf("observed entry: writer %q tool %q surface %q citations %+v", e.Writer, e.ToolName, e.Surface, e.Citations)
	}
	if c := e.Citations[0]; c.Read != domain.CitedReadGetObject || c.Namespace != ns || len(c.EntityIDs) != 1 || c.EntityIDs[0] != entity {
		t.Fatalf("citation: %+v", c)
	}
	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries WHERE id = $1 AND writer = $2 AND citations IS NOT NULL
		AND surface = 'mcp'`,
		e.ID, writer).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("the entry is not stored with its citations and the mcp surface: %d %v", stored, err)
	}
}

// The run ledger reaches the endpoint in boot (ENG-2714), pinned in source as
// the identity resolver is: dropping the argument leaves every external
// agent's object read off the ledger and out of the exposure watch, silently.
func TestWiring_MCPEndpointReceivesTheRunLedger(t *testing.T) {
	call := readSource(t, "boot_tools.go")
	start := strings.Index(call, "startMCPEndpoint(")
	if start < 0 {
		t.Fatal("startMCPEndpoint call site not found")
	}
	end := strings.Index(call[start:], "\n\tif err != nil")
	if end < 0 {
		t.Fatal("could not delimit the startMCPEndpoint call")
	}
	if !strings.Contains(call[start:start+end], "b.runLedger") {
		t.Fatal("startMCPEndpoint is no longer handed the late-bound run ledger; object reads over " +
			"the MCP endpoint would never reach the ledger's citation observers (ENG-2714)")
	}
}
