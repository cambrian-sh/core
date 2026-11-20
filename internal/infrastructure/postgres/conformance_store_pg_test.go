package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ADR-0161 D3 conformance storage against a real, migrated Postgres
// (PG_TEST_DSN; 0074). Rows use the "pgconf" namespace.
func newConformanceStore(t *testing.T) (*PgConformanceStore, *pgxpool.Pool, context.Context) {
	t.Helper()
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM characteristics WHERE namespace_id = 'pgconf'`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM conformance_evaluations WHERE namespace_id = 'pgconf'`)
	}
	clean()
	t.Cleanup(clean)
	return NewPgConformanceStore(pool), pool, ctx
}

// Versions append; an unchanged re-record appends nothing; every version is
// kept and read back exactly (decimal scale included).
func TestPg_ConformanceCharacteristicVersions(t *testing.T) {
	st, _, ctx := newConformanceStore(t)
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	c := domain.Characteristic{Namespace: "pgconf", Kind: "part", Property: "diameter", Name: "part.diameter rev C",
		Level:     domain.LevelPartRevision,
		Selectors: []domain.CharacteristicSelector{{Via: domain.SelectorProperty, Name: "revision", Value: "C"}},
		Target:    "25.00", LSL: "24.950", USL: "25.05", ValidFrom: &from, RecordedBy: "person:q"}
	v1, err := st.RecordCharacteristic(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if v1.Version != 1 || v1.ID == "" {
		t.Fatalf("first record: %+v", v1)
	}
	again, err := st.RecordCharacteristic(ctx, c)
	if err != nil || again.Version != 1 {
		t.Fatalf("unchanged re-record: v%d, %v; want v1", again.Version, err)
	}
	c.USL = "25.10"
	v2, err := st.RecordCharacteristic(ctx, c)
	if err != nil || v2.Version != 2 || v2.ID != v1.ID {
		t.Fatalf("changed record: %+v, %v", v2, err)
	}
	all, err := st.Characteristics(ctx, "pgconf", "part", "diameter")
	if err != nil || len(all) != 2 {
		t.Fatalf("versions: %d, %v", len(all), err)
	}
	if all[0].USL != "25.05" || all[1].USL != "25.10" || all[0].LSL != "24.950" {
		t.Fatalf("versions read back %+v / %+v", all[0], all[1])
	}
	if all[0].ValidFrom == nil || !all[0].ValidFrom.Equal(from) || len(all[0].Selectors) != 1 || all[0].RecordedBy != "person:q" {
		t.Fatalf("v1 read back %+v", all[0])
	}
	if _, err := st.RecordCharacteristic(ctx, domain.Characteristic{Namespace: "pgconf", Kind: "part", Property: "d",
		Level: domain.LevelDefault}); !errors.Is(err, domain.ErrCharacteristicInvalid) {
		t.Fatalf("a characteristic without limits: %v", err)
	}
}

// Evaluations append, replays are no-ops, re-judging keeps the original, and
// LatestEvaluations returns the newest per observation.
func TestPg_ConformanceEvaluationsAppendOnly(t *testing.T) {
	st, _, ctx := newConformanceStore(t)
	at := time.Date(2026, 6, 12, 9, 30, 0, 123456000, time.UTC)
	first := domain.ConformanceEvaluation{Namespace: "pgconf", EntityID: "part/P-1", Kind: "part", Property: "diameter",
		ObservationRef: "ref-1", EvidenceID: "ev-1", Value: "25.04", ObservedAt: at, Verdict: domain.VerdictInSpec,
		Characteristic: domain.CharacteristicRef{ID: "chr_c", Version: 1, Label: "rev C v1"},
		Inputs:         map[string]string{"property:revision": "C"}}
	ins, err := st.RecordEvaluation(ctx, first)
	if err != nil || !ins {
		t.Fatalf("first: %v %v", ins, err)
	}
	if ins, err := st.RecordEvaluation(ctx, first); err != nil || ins {
		t.Fatalf("replay: inserted=%v %v", ins, err)
	}
	second := first
	second.Verdict = domain.VerdictOutOfSpec
	second.Characteristic = domain.CharacteristicRef{ID: "chr_d", Version: 1, Label: "D-1 v1"}
	second.Inputs = map[string]string{"link:produced_in": "work_order/WO-9", "property:revision": "C"}
	second.Supersedes = domain.ConformanceEvaluationID(first)
	if ins, err := st.RecordEvaluation(ctx, second); err != nil || !ins {
		t.Fatalf("re-judge: %v %v", ins, err)
	}
	hist, err := st.Evaluations(ctx, "pgconf", "ref-1")
	if err != nil || len(hist) != 2 {
		t.Fatalf("history: %d %v", len(hist), err)
	}
	if hist[0].Characteristic.ID != "chr_c" || hist[1].Supersedes != hist[0].ID || !hist[0].ObservedAt.Equal(at) {
		t.Fatalf("history %+v", hist)
	}
	latest, err := st.LatestEvaluations(ctx, "pgconf", "part/P-1")
	if err != nil || len(latest) != 1 || latest[0].Verdict != domain.VerdictOutOfSpec || latest[0].Inputs["link:produced_in"] != "work_order/WO-9" {
		t.Fatalf("latest %+v %v", latest, err)
	}
	if _, err := st.RecordEvaluation(ctx, domain.ConformanceEvaluation{Namespace: "pgconf", EntityID: "e", Property: "p",
		ObservationRef: "r", Value: "1", Verdict: "maybe"}); err == nil {
		t.Fatal("an unknown verdict must be refused")
	}
}
