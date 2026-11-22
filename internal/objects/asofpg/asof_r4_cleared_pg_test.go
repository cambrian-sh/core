package asofpg_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
)

// R4 (ADR-0161 D5/D6, ENG-2424): for random set / clear / re-set histories over
// two sources, written through the real store, every as-of read at every op
// boundary (both views) and the current read equal a brute-force replay in
// which a clear means "no value from that source from then on"; and no
// history yields a cleared row for a property that never had a value from
// that source.
func TestPg_A1_R4_ClearedHistoriesEqualAReplay(t *testing.T) {
	const ns = "ao-r4"
	e := newAOEnv(t, ns)
	early := e.boundary().Add(-time.Hour)
	evOf := map[string]domain.EvidenceID{
		"erp": e.evidence(ns, "r4-erp", "erp", nil, early),
		"crm": e.evidence(ns, "r4-crm", "crm", nil, early),
	}
	base := early.Add(-24 * time.Hour)
	run := 0
	checkRounds(t, func(rt *rapid.T) {
		run++
		entity := fmt.Sprintf("%s/r4-%d", aoOrder, run)
		type row struct {
			src     string
			clear   bool
			val     float64
			at      time.Time
			seq, op int
		}
		var stored []row
		var bounds []time.Time
		n := rapid.IntRange(1, 8).Draw(rt, "ops")
		for op := 0; op < n; op++ {
			src := rapid.SampledFrom([]string{"erp", "crm"}).Draw(rt, "src")
			clear := rapid.Bool().Draw(rt, "clear")
			at := base.Add(time.Duration(rapid.IntRange(0, 10).Draw(rt, "at")) * time.Minute)
			val := float64(rapid.IntRange(1, 3).Draw(rt, "val"))
			// The model's admission: the source's latest stored row (event time,
			// then arrival) is a value.
			var latest *row
			for i := range stored {
				r := &stored[i]
				if r.src == src && (latest == nil || r.at.After(latest.at) || (r.at.Equal(latest.at) && r.seq > latest.seq)) {
					latest = r
				}
			}
			admit := !clear || (latest != nil && !latest.clear)
			v := num(val)
			if clear {
				v = domain.StatementValue{Type: domain.ValueTypeCleared}
			}
			v.Predicate = "qty"
			_, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: "qty",
				Value: v, OccurredAt: at, EvidenceID: evOf[src], SourceRef: fmt.Sprintf("r4-%d-%d", run, op)})
			switch {
			case admit && err != nil:
				rt.Fatalf("op %d: %v", op, err)
			case !admit && !errors.Is(err, domain.ErrNothingToClear):
				rt.Fatalf("op %d: a clear with nothing to clear: %v, want ErrNothingToClear", op, err)
			}
			if admit {
				stored = append(stored, row{src: src, clear: clear, val: val, at: at, seq: len(stored), op: op})
			}
			bounds = append(bounds, e.boundary())
		}
		// Brute force at boundary j (rows applied by op j): per source the
		// latest row; a cleared source has no value; the winner is the
		// latest value among the rest.
		want := func(j int) (val float64, has, cleared bool) {
			latest := map[string]row{}
			for _, r := range stored {
				if r.op > j {
					continue
				}
				if l, ok := latest[r.src]; !ok || r.at.After(l.at) || (r.at.Equal(l.at) && r.seq > l.seq) {
					latest[r.src] = r
				}
			}
			var win *row
			for _, r := range latest {
				if r.clear {
					cleared = true
					continue
				}
				if win == nil || r.at.After(win.at) || (r.at.Equal(win.at) && r.seq > win.seq) {
					rr := r
					win = &rr
				}
			}
			if win == nil {
				return 0, false, cleared
			}
			return win.val, true, false
		}
		check := func(what string, v domain.ObjectView, err error, j int) {
			wv, has, cleared := want(j)
			if errors.Is(err, domain.ErrObjectNotFound) {
				if has {
					rt.Fatalf("%s: not found, want qty=%v", what, wv)
				}
				return
			}
			if err != nil {
				rt.Fatalf("%s: %v", what, err)
			}
			var got *domain.ObjectProperty
			for i := range v.Properties {
				if v.Properties[i].Property == "qty" {
					got = &v.Properties[i]
				}
			}
			gotCleared := false
			for _, c := range v.Cleared {
				gotCleared = gotCleared || c.Property == "qty"
			}
			switch {
			case has && (got == nil || got.Value.Number != wv):
				rt.Fatalf("%s: qty %+v, want %v", what, got, wv)
			case !has && got != nil:
				rt.Fatalf("%s: qty %+v, want no value", what, got)
			case gotCleared != cleared:
				rt.Fatalf("%s: cleared marker %v, want %v", what, gotCleared, cleared)
			}
		}
		for j, b := range bounds {
			// observed: the rows applied by T. reconstructed: the rows learned
			// by T — every evidence row here was received before the first op,
			// so every stored row, whenever it was applied.
			for view, upTo := range map[string]int{domain.ObjectViewObserved: j, domain.ObjectViewReconstructed: n - 1} {
				v, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, entity, domain.ObjectAsOf{At: b, View: view})
				check(fmt.Sprintf("%s as of op %d", view, j), v, err, upTo)
			}
		}
		v, err := e.reader.Get(e.ctx, domain.ScopeMaintenance, ns, entity)
		check("current", v, err, n-1)
		var clears int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1 AND entity_id = $2
			AND value_type = 'cleared'`, ns, entity).Scan(&clears); err != nil {
			rt.Fatal(err)
		}
		wantClears := 0
		for _, r := range stored {
			if r.clear {
				wantClears++
			}
		}
		if clears != wantClears {
			rt.Fatalf("%d cleared rows stored, the replay admits %d", clears, wantClears)
		}
	})
}
