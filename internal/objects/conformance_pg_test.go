package objects_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// ADR-0161 D3: GetObject shows the latest characteristic evaluation of each
// current value's observation — never one of an older value, and only beside
// a value the caller may see.
func TestPg_GetObjectShowsTheCurrentValuesConformance(t *testing.T) {
	e := newLPEnv(t, "lptest-conf")
	e.seedEvidence("cf-")
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM conformance_evaluations WHERE namespace_id = $1`, e.ns)
	})
	_, _ = e.pool.Exec(e.ctx, `DELETE FROM conformance_evaluations WHERE namespace_id = $1`, e.ns)
	e.mustObserve("lporder/o1", "total", num(40), 0, fixtureEvidenceID("cf-south"), "t-old")
	e.mustObserve("lporder/o1", "total", num(42), time.Hour, fixtureEvidenceID("cf-south"), "t-new")
	store := postgres.NewPgConformanceStore(e.pool)
	judge := func(ref, value string, at time.Time, verdict domain.ConformanceVerdict, ver int, supersedes string) string {
		t.Helper()
		ev := domain.ConformanceEvaluation{Namespace: e.ns, EntityID: "lporder/o1", Kind: "lporder", Property: "total",
			ObservationRef: ref, EvidenceID: fixtureEvidenceID("cf-south"), Value: value, ObservedAt: at, Verdict: verdict,
			Characteristic: domain.CharacteristicRef{ID: "chr_t", Version: ver, Label: fmt.Sprintf("lporder.total v%d", ver)},
			Supersedes:     supersedes}
		if _, err := store.RecordEvaluation(e.ctx, ev); err != nil {
			t.Fatal(err)
		}
		return domain.ConformanceEvaluationID(ev)
	}
	judge("t-old", "40", base, domain.VerdictInSpec, 1, "")
	first := judge("t-new", "42", base.Add(time.Hour), domain.VerdictInSpec, 1, "")
	judge("t-new", "42", base.Add(time.Hour), domain.VerdictOutOfSpec, 2, first)

	v, err := e.reader.Get(e.ctx, domain.ScopeMaintenance, e.ns, "lporder/o1")
	if err != nil {
		t.Fatal(err)
	}
	var total *domain.ObjectProperty
	for i := range v.Properties {
		if v.Properties[i].Property == "total" {
			total = &v.Properties[i]
		}
	}
	if total == nil || total.Value.Number != 42 {
		t.Fatalf("total: %+v", v.Properties)
	}
	c := total.Conformance
	if c == nil || c.Verdict != domain.VerdictOutOfSpec || c.Characteristic.Version != 2 || c.ObservationRef != "t-new" ||
		c.Supersedes != first || c.Value != "42" {
		t.Fatalf("conformance of the current value: %+v", c)
	}
	// ENG-2582: an evaluation recorded with no time is stamped by the database
	// clock, so an as-of read at a database boundary taken before it never
	// shows it — whatever the host clock says.
	var boundary time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT clock_timestamp()`).Scan(&boundary); err != nil {
		t.Fatal(err)
	}
	third := judge("t-new", "42", base.Add(time.Hour), domain.VerdictInSpec, 3, domain.ConformanceEvaluationID(domain.ConformanceEvaluation{
		Namespace: e.ns, ObservationRef: "t-new", Verdict: domain.VerdictOutOfSpec,
		Characteristic: domain.CharacteristicRef{ID: "chr_t", Version: 2, Label: "lporder.total v2"}, Supersedes: first}))
	hist, err := store.Evaluations(e.ctx, e.ns, "t-new")
	if err != nil || len(hist) != 3 || hist[2].ID != third || !hist[2].EvaluatedAt.After(boundary) {
		t.Fatalf("the unstamped evaluation is stamped after the database boundary: %+v %v (boundary %s)", hist, err, boundary)
	}
	asOf, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, e.ns, "lporder/o1", domain.ObjectAsOf{At: boundary, View: domain.ObjectViewObserved})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range asOf.Properties {
		if p.Property == "total" && (p.Conformance == nil || p.Conformance.Characteristic.Version != 2) {
			t.Fatalf("as of the boundary, total's conformance = %+v; want version 2, not the later version 3", p.Conformance)
		}
	}

	// North cannot read south's total, so neither the value nor its judgement shows.
	v, err = e.reader.Get(e.ctx, northOnly, e.ns, "lporder/o1")
	if err == nil {
		for _, p := range v.Properties {
			if p.Property == "total" || p.Conformance != nil {
				t.Fatalf("north sees %+v", p)
			}
		}
	}
}
