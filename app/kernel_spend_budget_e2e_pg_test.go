package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/storage"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/substrate/operator/operatortest"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// CAMBR-FT123 end to end (ADR-2112, owner decisions CAMBR-QN42, QN43, QN49).
//
// Real path: a fresh migrated PostgreSQL database (the kernel's spend is one
// row per day for "system:kernel", so the shared test database cannot hold it),
// the boot helper buildSpendMeter over the real spend store, the real Provider
// door (GeneratorFor(PurposeFacts), the metered generator), the memory stack
// NewMemoryStack builds with fact extraction and the derivation journal on, the
// operator plane's GetDerivationJournal and SetConfig, and the config writer
// wired by wireSpendBudgetWrites as composeOperator wires it. Only the model
// server is a stand-in.
//
// A document's live fact call fails (the model server is down), so its job goes
// to the journal. The journal's retry runs as the kernel, whose daily budget of
// 1 USD has 0.99 USD spent; the call is priced at most 0.05 USD, so the meter
// refuses it before the model server sees it, and the job waits.

const kernelBudgetKey = "execution.llm.spend_budgets.system:kernel.day"

// budgetModel is an OpenAI-compatible model server. While down it answers 503.
// Up, a prompt that carries tok gets one fact quoting tok; any other prompt "ok".
// Each answer reports 10 output tokens, 0.01 USD at the test's price.
type budgetModel struct {
	tok         string
	up          atomic.Bool
	hits, facts atomic.Int32
	srv         *httptest.Server
}

func newBudgetModel(t *testing.T, tok string) *budgetModel {
	m := &budgetModel{tok: tok}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.hits.Add(1)
		if !m.up.Load() {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		content := "ok"
		if strings.Contains(string(body), m.tok) {
			m.facts.Add(1)
			content = fmt.Sprintf(`{"facts":[{"subject":"ledger","attribute":"named","value":%q,"passage":1,"quote":%q}]}`, m.tok, m.tok)
		}
		reply, _ := json.Marshal(map[string]any{
			"id": "o", "object": "chat.completion", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": content}}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// freshMigratedDatabase creates a disposable database beside PG_TEST_DSN's,
// migrates it to HEAD and drops it after the test.
func freshMigratedDatabase(t *testing.T) (string, int) {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping the kernel budget end-to-end test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect PG_TEST_DSN: %v", err)
	}
	defer admin.Close(ctx)
	name := pgscratch.UniqueDatabaseName("cambrian_test_ft123")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Logf("drop %s: %v", name, err)
			return
		}
		defer c.Close(context.Background())
		if _, err := c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Logf("drop %s: %v", name, err)
		}
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("PG_TEST_DSN: %v", err)
	}
	u.Path = "/" + name
	ext, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatalf("connect scratch database: %v", err)
	}
	if _, err := ext.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil {
		t.Fatalf("create vector extension: %v", err)
	}
	ext.Close(ctx)
	dim, err := pgscratch.EnsureMigrated(ctx, u.String())
	if err != nil {
		t.Fatalf("migrate scratch database: %v", err)
	}
	return u.String(), dim
}

// budgetKernel is one running kernel: its pool, provider, meter, memory stack
// and operator plane.
type budgetKernel struct {
	vec   *postgres.PgVectorAdapter
	p     *llm.Provider
	meter *llm.SpendMeter
	mem   *kernel.MemoryStack
	op    *operator.Service
	stop  func()
}

func bootBudgetKernel(t *testing.T, cfg *config.Config, model *budgetModel, budgets ...config.SpendBudgetConfig) *budgetKernel {
	t.Helper()
	ctx := context.Background()
	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatalf("NewPgVectorAdapter: %v", err)
	}
	// Output 1,000 USD per million tokens, at most 50 output tokens: a call's
	// worst case is 0.05 USD, an answer of 10 tokens costs 0.01 USD.
	p := budgetProvider(t, model.srv.URL, config.GeneratorConfig{ID: "paid", Provider: "ollama", Model: "m",
		TimeoutMs: 5000, MaxTokens: 50, CostPer1MOutput: 1000})
	exec := cfg.Execution
	exec.LLM.SpendBudgets = budgets
	meter, err := buildSpendMeter(exec, p, vec.Pool(), nil)
	if err != nil {
		t.Fatalf("buildSpendMeter: %v", err)
	}
	p.SetSpendMeter(meter)

	reg, err := domain.NewKindRegistry([]domain.KindSpec{domain.MemoryFactKindSpec()},
		[]domain.ResolutionAuthority{domain.ValidTimeSupersessionAuthority{}})
	if err != nil {
		t.Fatal(err)
	}
	ks := postgres.NewPgKnowledgeStore(vec.Pool(), reg)
	reader := postgres.NewPgFactItemReader(ks, "default", "ft123-model", cfg.Embedder.Dimensions)
	mem := kernel.NewMemoryStack(kernel.NewMemoryBackend(vec), nil, e2eHashEmbedder{dim: cfg.Embedder.Dimensions},
		cfg.Execution, nil, cfg.Chunker, p.GeneratorFor(domain.PurposeFacts),
		kernel.FactSubstrate{Store: ks, Reader: reader, Inspector: reader, EmbedModelID: "ft123-model",
			Documents: postgres.NewPgDocumentLifecycle(ks)}, kernel.RetrievalDeps{})
	if mem.FactExtractor == nil || mem.Derivations == nil || mem.ChunkTripletsBatcher == nil {
		t.Fatal("the composed stack must carry the fact extractor, the triplet batcher and the derivation journal")
	}
	mem.ChunkTripletsBatcher.UseExtractor(noTriplets{})
	mem.IngestionManager.SetChunkTripletsBatcher(mem.ChunkTripletsBatcher)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mem.Start(runCtx) }()

	store, err := storage.OpenConfigStore(filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	audit, err := postgres.NewPgAuditStore(ctx, vec.Pool())
	if err != nil {
		t.Fatal(err)
	}
	writer := wireSpendBudgetWrites(configWriteSource{store: store}, meter, p, mem.Derivations)
	op := operatortest.New(t, nil, func(d *operator.Deps, o *operator.Options) {
		d.Audit = audit
		o.Derivations = mem.Derivations
		o.ConfigWriter = writer
	})
	var once sync.Once
	k := &budgetKernel{vec: vec, p: p, meter: meter, mem: mem, op: op}
	k.stop = func() {
		once.Do(func() {
			cancel()
			<-done
			mem.Shutdown(context.Background())
			_ = store.Close()
			vec.Close()
		})
	}
	t.Cleanup(k.stop)
	return k
}

func (k *budgetKernel) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := k.vec.Pool().QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func waitBudget(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func budgetE2EConfig(t *testing.T) *config.Config {
	t.Helper()
	dsn, dim := freshMigratedDatabase(t)
	cfg := config.DefaultConfig()
	pgscratch.ApplyToConfig(t, cfg, dsn, dim)
	cfg.Execution.Facts.ExtractEnabled = true
	cfg.Execution.Facts.Workers = 1
	cfg.Execution.Facts.SupersessionEnabled = false
	cfg.Execution.Facts.AssessmentsEnabled = false
	cfg.Execution.Ingestion.SyncIngestWaitForKG = false
	cfg.Execution.Ingestion.SyncIngestWaitForFacts = false
	cfg.Execution.Ingestion.DerivationRecoveryIntervalMs = 100
	cfg.Execution.Ingestion.DerivationRetryBaseMs = 100
	cfg.Execution.Ingestion.DerivationRetryMaxMs = 100
	cfg.Execution.Retrieval.HebbianEnabled = false
	if !cfg.Execution.Ingestion.DerivationJournalEnabled {
		t.Fatal("the derivation journal must be on by default")
	}
	return cfg
}

// pausedJob ingests one document while the model server is down, spends 0.99
// of the kernel's 1 USD day, and waits until the journal's retry is refused by
// the kernel's budget. It returns the document id.
func pausedJob(t *testing.T, k *budgetKernel, model *budgetModel) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := postgres.NewPgSpendBudgetStore(k.vec.Pool()).AddSpend(ctx, llm.KernelBudgetPrincipal, now, 0.99); err != nil {
		t.Fatal(err)
	}
	writer := "ft123-writer"
	wctx := domain.WithScope(domain.WithPrincipal(ctx, domain.AgentPrincipal(writer)),
		&domain.TagPredicate{Bypass: true, Owners: []string{writer}})
	body := fmt.Sprintf("The %s ledger records the quarterly reconciliation of the main account. ", model.tok) +
		strings.Repeat("Ordinary operating notes about the reconciliation follow here. ", 6)
	entity, err := k.mem.IngestionManager.ProcessSync(wctx, domain.ExternalDocument{
		SourceURI: "ingest_memory://ft123/" + model.tok, SourceType: "file_drop", Title: "ledger " + model.tok,
		Body: body, Author: writer, Timestamp: now,
	})
	if err != nil {
		t.Fatalf("ProcessSync: %v", err)
	}
	var doc string
	if err := k.vec.Pool().QueryRow(ctx, `SELECT document_id FROM chunks WHERE id = $1`, entity).Scan(&doc); err != nil {
		t.Fatalf("document of %s: %v", entity, err)
	}
	waitBudget(t, "the fact job to wait on the kernel's budget", func() bool {
		return k.count(t, `SELECT count(*) FROM derivation_jobs WHERE kind = 'facts' AND document_id = $1 AND paused_at IS NOT NULL`, doc) == 1
	})
	return doc
}

// Scenario: ENGINE-REQ-36 Kernel budget pauses background work
// Scenario: ENGINE-REQ-36 The operator sees the pause
// Scenario: ENGINE-REQ-36 A person's calls ignore the kernel's budget
// Scenario: ENGINE-REQ-36 Paused work resumes when the limit is raised
func TestPg_KernelBudgetPausesBackgroundWorkAndARaiseResumesIt(t *testing.T) {
	cfg := budgetE2EConfig(t)
	ctx := context.Background()
	model := newBudgetModel(t, fmt.Sprintf("zqft%d", time.Now().UnixNano()))
	k := bootBudgetKernel(t, cfg, model,
		config.SpendBudgetConfig{Principal: llm.KernelBudgetPrincipal, Period: "day", LimitUSD: 1},
		config.SpendBudgetConfig{Principal: "user:alice", Period: "day", LimitUSD: 1})
	doc := pausedJob(t, k, model)
	model.up.Store(true) // from now on only a budget keeps the model server unused
	hitsAtPause := model.hits.Load()

	// The job waits: no failed attempt was counted for the refusal, the
	// refusal names the budget, and the job is due when the UTC day ends.
	var attempts int
	var lastError string
	var next time.Time
	var dead bool
	if err := k.vec.Pool().QueryRow(ctx, `SELECT attempts, last_error, next_attempt_at, dead_at IS NOT NULL
		FROM derivation_jobs WHERE kind = 'facts' AND document_id = $1`, doc).Scan(&attempts, &lastError, &next, &dead); err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if dead || attempts != 1 || !strings.Contains(lastError, "budget") || !next.Equal(day.Add(24*time.Hour)) {
		t.Fatalf("paused job: attempts=%d (want 1: the live failure only) dead=%v last_error=%q next=%v (want %v)",
			attempts, dead, lastError, next.UTC(), day.Add(24*time.Hour))
	}
	spend, err := postgres.NewPgSpendBudgetStore(k.vec.Pool()).Spend(ctx, llm.KernelBudgetPrincipal, day, day.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if spend.Refusals < 1 {
		t.Fatalf("kernel spend %+v: the refusal was not counted", spend)
	}
	time.Sleep(500 * time.Millisecond) // five recovery passes
	if model.hits.Load() != hitsAtPause || k.count(t, `SELECT count(*) FROM derivation_jobs WHERE kind = 'facts' AND document_id = $1 AND paused_at IS NOT NULL AND attempts = 1`, doc) != 1 {
		t.Fatalf("the paused job ran or failed again: model hits %d → %d", hitsAtPause, model.hits.Load())
	}

	// The operator sees the pause.
	opctx := ctx // the handlers are called directly; the interceptor would add the principal
	jr, err := k.op.GetDerivationJournal(opctx, &pb.GetDerivationJournalOpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var facts *pb.DerivationBacklogOp
	for _, kb := range jr.Kinds {
		if kb.Kind == string(domain.DerivationFacts) {
			facts = kb
		}
	}
	if facts == nil || facts.Paused != 1 || facts.Pending < 1 || jr.Counters.GetPaused() < 1 {
		t.Fatalf("GetDerivationJournal does not report the pause: kinds %+v counters %+v", jr.Kinds, jr.Counters)
	}

	// Alice, with budget left, is served although the kernel's budget is used up.
	alice := domain.WithPrincipal(ctx, domain.UserPrincipal("alice"))
	if _, err := k.p.GeneratorFor(domain.PurposePlanner).Generate(alice, "hello"); err != nil {
		t.Fatalf("alice's call was refused: %v", err)
	}
	if model.hits.Load() != hitsAtPause+1 {
		t.Fatalf("alice's call did not reach the model server")
	}

	// An invalid write is rejected and leaves the budgets in force unchanged.
	bad, err := k.op.SetConfig(opctx, &pb.SetConfigOpRequest{CommandId: "ft123-bad", Reason: "test",
		Values: map[string]float64{kernelBudgetKey: -1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad.Outcomes) != 1 || bad.Outcomes[0].Effect != operator.EffectRejected || k.meter.Budgets()[0].LimitUSD != 1 {
		t.Fatalf("invalid write: outcomes %+v, budgets %+v", bad.Outcomes, k.meter.Budgets())
	}

	// The operator raises the limit: the write is live and the job runs now,
	// long before the UTC day ends.
	raise, err := k.op.SetConfig(opctx, &pb.SetConfigOpRequest{CommandId: "ft123-raise", Reason: "raise the kernel budget",
		Values: map[string]float64{kernelBudgetKey: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(raise.Outcomes) != 1 || raise.Outcomes[0].Effect != operator.EffectLive {
		t.Fatalf("raise: outcomes %+v, want one live write", raise.Outcomes)
	}
	waitBudget(t, "the resumed job to complete", func() bool {
		return k.count(t, `SELECT count(*) FROM derivation_jobs WHERE document_id = $1`, doc) == 0
	})
	if c := k.count(t, `SELECT count(*) FROM statement_values WHERE predicate = 'value' AND value_text = $1`, model.tok); c != 1 {
		t.Fatalf("facts stored = %d, want exactly 1", c)
	}
	if model.facts.Load() != 1 {
		t.Fatalf("fact calls served = %d, want exactly 1", model.facts.Load())
	}
	if n := k.count(t, `SELECT count(*) FROM operator_audit WHERE action_type = 'set_config'`); n < 2 {
		t.Fatalf("audited config writes = %d, want both writes audited", n)
	}
}

// Scenario: ENGINE-REQ-36 Paused work survives a restart
func TestPg_KernelBudgetPausedWorkSurvivesARestart(t *testing.T) {
	cfg := budgetE2EConfig(t)
	model := newBudgetModel(t, fmt.Sprintf("zqfr%d", time.Now().UnixNano()))
	a := bootBudgetKernel(t, cfg, model, config.SpendBudgetConfig{Principal: llm.KernelBudgetPrincipal, Period: "day", LimitUSD: 1})
	doc := pausedJob(t, a, model)
	a.stop() // the kernel stops with the job waiting

	model.up.Store(true)
	b := bootBudgetKernel(t, cfg, model, config.SpendBudgetConfig{Principal: llm.KernelBudgetPrincipal, Period: "day", LimitUSD: 2})
	waitBudget(t, "the restarted kernel to complete the job", func() bool {
		return b.count(t, `SELECT count(*) FROM derivation_jobs WHERE document_id = $1`, doc) == 0
	})
	if c := b.count(t, `SELECT count(*) FROM statement_values WHERE predicate = 'value' AND value_text = $1`, model.tok); c != 1 {
		t.Fatalf("facts stored = %d, want exactly 1", c)
	}
	if model.facts.Load() != 1 {
		t.Fatalf("fact calls served = %d, want exactly 1", model.facts.Load())
	}
}
