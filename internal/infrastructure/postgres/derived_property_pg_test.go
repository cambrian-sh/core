package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0161 D1 (U3, write side): a derived property is written only by its own
// function — an observation whose evidence comes from any other source (a
// mapping's ingress, a direct write without evidence) is refused with
// ErrKindRefused; one whose evidence source is domain.DerivedSource(function)
// lands.
func TestPg_DerivedPropertyRefusesSourceValues(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const ns = "derived-test"
	clean := func() {
		for _, q := range []string{
			`DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE namespace_id = $1)`,
			`DELETE FROM evidence WHERE namespace_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, ns); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)

	reg, err := domain.NewKindRegistry([]domain.KindSpec{{Kind: "dorder", Predicates: map[string]domain.ValueSpec{
		"margin":  {Type: "number", Origin: &domain.PropertyOrigin{Derived: &domain.DerivedOrigin{Function: "margin@1", Inputs: []string{"revenue"}}}},
		"revenue": {Type: "number"},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := NewPgEventStore(pool, reg)
	evidence := NewPgEvidenceStore(pool)
	ev := func(source, key string) domain.EvidenceID {
		t.Helper()
		id, _, err := evidence.Insert(ctx, domain.Evidence{NamespaceID: ns, SourceID: source, SourceKey: key, SourceRevision: "1",
			ContentHash: domain.CID("sha256:" + source + key), Classification: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	observe := func(pred string, evID domain.EvidenceID, ref string) error {
		_, err := events.RecordObservation(ctx, domain.Observation{NamespaceID: ns, EntityID: "dorder/O-1", Predicate: pred,
			Value: domain.StatementValue{Type: "number", Number: 0.3}, OccurredAt: at, EvidenceID: evID, SourceRef: ref})
		return err
	}
	if err := observe("margin", ev("ingress:erp", "O-1"), "erp-margin"); !errors.Is(err, domain.ErrKindRefused) {
		t.Errorf("a mapping's value of a derived property: %v, want ErrKindRefused", err)
	}
	if err := observe("margin", "", "no-evidence-margin"); !errors.Is(err, domain.ErrKindRefused) {
		t.Errorf("a value of a derived property without evidence: %v, want ErrKindRefused", err)
	}
	if err := observe("margin", ev(domain.DerivedSource("margin@1"), "O-1"), "derived-margin"); err != nil {
		t.Errorf("the function's own value: %v, want it written", err)
	}
	if err := observe("revenue", ev("ingress:erp", "O-1r"), "erp-revenue"); err != nil {
		t.Errorf("a source property: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1`, ns).Scan(&n); err != nil || n != 2 {
		t.Errorf("stored observations = %d (%v), want the derived value and the revenue", n, err)
	}
}
