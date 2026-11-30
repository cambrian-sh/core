package asofpg_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3262, ADR-0192 D3: the known view's `history` option dates a row
// without a recording time by its own event time only when its evidence is a
// declared history load (evidence.history_load, migration 0095). A live row
// of the same shape keeps the strict rule. Two rows: both with event time E
// before T and learned at L after T, no recording time; one from a history
// load, one live.
func TestPg_ENG3262_HistoryOptionDatesOnlyDeclaredHistoryLoads(t *testing.T) {
	e := newAOEnv(t, "ao-hist")
	ns := "ao-hist"
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	ev, at, learned := base.Add(10*time.Minute), base.Add(time.Hour), base.Add(10*time.Hour)
	pub := []string{"public"}
	hist := e.evidence(ns, ns+"-hist", "ingress:board-log", pub, learned)
	live := e.evidence(ns, ns+"-live", "ingress:board-live", pub, learned)
	if _, err := e.pool.Exec(e.ctx, `UPDATE evidence SET history_load = TRUE WHERE id = evidence_id_key($1)`, string(hist)); err != nil {
		t.Fatal(err) // fixture: the capture of a history-lane delivery sets it (TestPg_ENG3262_CaptureMarksAHistoryLoad)
	}
	e.observe(ns, aoOrder+"/H-1", "qty", num(3), ev, hist, "h-1-qty", nil)
	e.observe(ns, aoOrder+"/L-1", "qty", num(4), ev, live, "l-1-qty", nil)
	get := func(entity, unrecorded string, when time.Time) (domain.ObjectProperty, bool) {
		t.Helper()
		v, err := e.reader.GetAsOf(e.ctx, aoReader, ns, entity, domain.ObjectAsOf{At: when, View: domain.ObjectViewKnown, Unrecorded: unrecorded})
		if err != nil {
			return domain.ObjectProperty{}, false
		}
		for _, p := range v.Properties {
			if p.Property == "qty" {
				return p, true
			}
		}
		return domain.ObjectProperty{}, false
	}
	p, ok := get(aoOrder+"/H-1", domain.ObjectUnrecordedHistory, at)
	if !ok || p.Value.Number != 3 || p.KnownBasis != domain.KnownBasisHistoryLoad || p.KnownAt == nil || !p.KnownAt.Equal(ev) {
		t.Fatalf("history load @T: %+v (found %v), want 3 known at its event time, basis history_load", p, ok)
	}
	if _, ok := get(aoOrder+"/L-1", domain.ObjectUnrecordedHistory, at); ok {
		t.Fatal("a live row without a recording time was dated by its event time under the history option")
	}
	if _, ok := get(aoOrder+"/H-1", domain.ObjectUnrecordedHistory, base); ok {
		t.Fatal("a history-load row was found before its event time")
	}
	// The default (exclude) sees neither before L; after L both, by learned time.
	for _, ent := range []string{aoOrder + "/H-1", aoOrder + "/L-1"} {
		if _, ok := get(ent, "", at); ok {
			t.Fatalf("%s found @T under exclude", ent)
		}
		if p, ok := get(ent, domain.ObjectUnrecordedHistory, learned.Add(time.Minute)); !ok || p.KnownAt == nil {
			t.Fatalf("%s after it was learned under history: %+v %v", ent, p, ok)
		}
	}
	// The observed view never estimates.
	if v, err := e.reader.GetAsOf(e.ctx, aoReader, ns, aoOrder+"/H-1", domain.ObjectAsOf{At: at, View: domain.ObjectViewObserved}); err == nil && len(v.Properties) > 0 {
		t.Fatalf("observed view @T: %+v", v.Properties)
	}
}
