package kernel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// ENG-2404 end to end (ADR-0161 D12), over the production composition: a real
// Postgres adapter, the raw PgErasureStore as the backend's eraser,
// NewMemoryStack with erasure on, and the erase called through
// MemoryStack.Eraser() (the enforcing chokepoint) as an operator. Alice — who
// has no personal notes and no tool-call arguments, only the history coverage
// she confirmed — is erased with the subject-wide memory_note_owners selector:
// her id on the coverage rows she confirmed becomes the erased marker, the rows
// stay confirmed (same time, same values), the receipt counts them; Bob's
// confirmation and an unconfirmed draft are untouched.
func TestPg_OperatorForget_ErasesAPersonsNameOnSourceCoverage(t *testing.T) {
	cfg := pgTestConfig(t)
	cfg.Execution.Erasure.Enabled = true
	ctx := context.Background()

	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatalf("NewPgVectorAdapter: %v", err)
	}
	t.Cleanup(vec.Close)
	pool := vec.Pool()
	backend := NewMemoryBackend(vec)
	backend.Eraser = postgres.NewPgErasureStore(postgres.NewPgDocumentLifecycle(postgres.NewPgKnowledgeStore(pool, nil)))
	mem := NewMemoryStack(backend, nil, nil, cfg.Execution, nil, cfg.Chunker, nil, FactSubstrate{}, RetrievalDeps{})
	if mem.Eraser() == nil {
		t.Fatal("erasure enabled but MemoryStack.Eraser() is nil")
	}

	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	alice, bob := "eng2404-alice-"+stamp, "eng2404-bob-"+stamp
	srcA, srcB, srcDraft := "ingress:eng2404-a-"+stamp, "ingress:eng2404-b-"+stamp, "ingress:eng2404-draft-"+stamp
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM source_history_coverage WHERE source_id IN ($1, $2, $3)`, srcA, srcB, srcDraft)
	})
	cov := postgres.NewPgSourceCoverageStore(pool)
	connected := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	draft := func(src string, props ...string) {
		t.Helper()
		var rows []domain.SourceCoverage
		for _, p := range props {
			rows = append(rows, domain.SourceCoverage{SourceID: src, Kind: "order", Property: p, Coverage: domain.CoverageOverwritten,
				ConnectedAt: connected, KnownGaps: "imports", DraftedBy: "connector:test", DraftedAt: connected})
		}
		if err := cov.DraftCoverage(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	draft(srcA, "qty", "ship_date")
	draft(srcB, "qty")
	draft(srcDraft, "qty")
	confirmedAt := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for src, who := range map[string]string{srcA: alice, srcB: bob} {
		if _, err := cov.ConfirmCoverage(ctx, domain.CoverageConfirmation{SourceID: src, By: domain.UserPrincipal(who), At: confirmedAt}); err != nil {
			t.Fatal(err)
		}
	}

	opCtx := domain.WithScope(domain.WithPrincipal(domain.WithPrincipalRoles(ctx, []string{"operator"}),
		domain.PrincipalRef{Kind: domain.PrincipalUser, ID: "eng2404-ops"}), domain.ScopeMaintenance)

	// Resolve finds her for her confirmations alone.
	cands, err := mem.Eraser().Resolve(opCtx, domain.ErasureSelector{MemoryNoteOwners: []string{alice}})
	if err != nil {
		t.Fatalf("resolve alice: %v", err)
	}
	if len(cands) != 1 || cands[0].Kind != domain.ErasureTargetMemoryNotesOwner || cands[0].ID != alice {
		t.Fatalf("resolve alice = %+v, want one memory_notes_owner candidate", cands)
	}

	rc, err := mem.Eraser().Erase(opCtx, domain.ErasureRequest{
		Reason: domain.ErasureReasonCompliance, Selector: domain.ErasureSelector{MemoryNoteOwners: []string{alice}},
	})
	if err != nil {
		t.Fatalf("erase alice: %v", err)
	}
	if rc.Counts["coverage_confirmers"] != 2 {
		t.Fatalf("receipt counts = %v, want coverage_confirmers 2", rc.Counts)
	}
	rows, err := cov.ListCoverage(ctx, srcA)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("alice's source has %d rows, want 2 (rows are kept)", len(rows))
	}
	for _, r := range rows {
		if r.ConfirmedBy != (domain.PrincipalRef{ID: domain.CoverageConfirmerErased, Kind: domain.PrincipalUser}) {
			t.Errorf("%s confirmed by %s, want user:%s", r.Key(), r.ConfirmedBy, domain.CoverageConfirmerErased)
		}
		if !r.Confirmed() || !r.ConfirmedAt.Equal(confirmedAt) || r.Coverage != domain.CoverageOverwritten || r.KnownGaps != "imports" {
			t.Errorf("%s lost its confirmation or values: %+v", r.Key(), r)
		}
	}
	var held int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM source_history_coverage WHERE confirmed_by = $1`, alice).Scan(&held); err != nil || held != 0 {
		t.Fatalf("rows still naming alice: %d (%v)", held, err)
	}
	if rows, err := cov.ListCoverage(ctx, srcB); err != nil || len(rows) != 1 || rows[0].ConfirmedBy != domain.UserPrincipal(bob) {
		t.Fatalf("bob's confirmation touched: %+v %v", rows, err)
	}
	if rows, err := cov.ListCoverage(ctx, srcDraft); err != nil || len(rows) != 1 || rows[0].Confirmed() {
		t.Fatalf("an unconfirmed draft changed: %+v %v", rows, err)
	}
	// Nothing of hers left: a second subject-wide erase finds nothing.
	if _, err := mem.Eraser().Erase(opCtx, domain.ErasureRequest{
		Reason: domain.ErasureReasonCorrection, Selector: domain.ErasureSelector{MemoryNoteOwners: []string{alice, "x"}},
	}); err == nil {
		t.Fatal("a second erase of alice (nothing left) must report nothing to erase")
	}
}
