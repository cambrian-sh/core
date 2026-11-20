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

// ADR-0161 D2 (write side): a typed row carries the unit of its stored value;
// a row in another unit than the property's declared storage unit is refused
// (the mapping converts), and a count-like property without a storage unit
// keeps each row's source unit.
func TestPg_ObservationUnitAgainstDeclaredUnit(t *testing.T) {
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
	const ns = "unit-test"
	clean := func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM observations WHERE namespace_id = $1`, ns); err != nil {
			t.Logf("cleanup: %v", err)
		}
	}
	clean()
	t.Cleanup(clean)

	reg, err := domain.NewKindRegistry([]domain.KindSpec{{Kind: "upart", Predicates: map[string]domain.ValueSpec{
		"diameter": {Type: "number", Quantity: &domain.Quantity{Kind: "length", Unit: "mm"}},
		"packed":   {Type: "number", Quantity: &domain.Quantity{Kind: "count"}},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := NewPgEventStore(pool, reg)
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	observe := func(pred, unit, ref string, v float64) error {
		_, err := events.RecordObservation(ctx, domain.Observation{NamespaceID: ns, EntityID: "upart/P-1", Predicate: pred,
			Value: domain.StatementValue{Type: "number", Number: v}, OccurredAt: at, SourceRef: ref, Unit: unit})
		return err
	}
	if err := observe("diameter", "mm", "d-mm", 25.4); err != nil {
		t.Errorf("a row in the declared unit: %v", err)
	}
	if err := observe("diameter", "in", "d-in", 1); !errors.Is(err, domain.ErrKindRefused) {
		t.Errorf("an unconverted row: %v, want ErrKindRefused", err)
	}
	if err := observe("packed", "box", "p-box", 3); err != nil {
		t.Errorf("a count-like row in its source unit: %v", err)
	}
	rows, err := pool.Query(ctx, `SELECT source_ref, unit FROM observations WHERE namespace_id = $1 ORDER BY source_ref`, ns)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var ref, unit string
		if err := rows.Scan(&ref, &unit); err != nil {
			t.Fatal(err)
		}
		got[ref] = unit
	}
	if len(got) != 2 || got["d-mm"] != "mm" || got["p-box"] != "box" {
		t.Errorf("stored units = %v, want d-mm:mm and p-box:box only", got)
	}
}
