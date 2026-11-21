package asofpg_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
)

// runR1Erasure is R1's erasure case (ADR-0161 D12, M1-T12): a random history
// of deliveries (late arrivals), mapping repairs, retirements and
// reinstatements, then an ADR-0137 erase of a random part of the evidence
// through the REAL erasure store. At sampled boundaries, in both views, the
// as-of answer equals the replay of the surviving rows, and every erased row
// the view admitted at T is reported as erased (kind, property, source):
// nothing more, nothing less. An object whose every input was erased is
// answered with the report, not "not found".
func runR1Erasure(rt *rapid.T, e *aoEnv, ns string, round int) {
	e.clean(ns)
	bg := context.Background()
	_, _ = e.pool.Exec(bg, `DELETE FROM typed_row_erasures WHERE namespace_id = $1`, ns) // best-effort reset of the test namespace
	m := &r1Model{rets: map[string][]r1Ret{}, bounds: []time.Time{e.boundary()}}
	evOf := map[int]string{} // row -> its evidence id (= its source_key)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	nOps := rapid.IntRange(2, 12).Draw(rt, "ops")
	for op := 1; op <= nOps; op++ {
		var live, retired []int
		for i, r := range m.rows {
			if _, ret := m.retiredNow(r.ref); ret {
				retired = append(retired, i)
			} else {
				live = append(live, i)
			}
		}
		switch k := rapid.IntRange(0, 4).Draw(rt, "op"); {
		case k <= 1 || len(m.rows) == 0:
			learned := op - 1
			if rapid.Bool().Draw(rt, "late") {
				learned = rapid.IntRange(0, op-1).Draw(rt, "learned")
			}
			r := r1Row{entity: rapid.SampledFrom(r1Entities).Draw(rt, "entity"), pred: rapid.SampledFrom([]string{"status", "qty"}).Draw(rt, "pred"),
				source: rapid.SampledFrom([]string{"erp", "crm"}).Draw(rt, "source"), op: op, learned: learned, repairs: -1,
				eventAt: base.Add(time.Duration(rapid.IntRange(0, 1000).Draw(rt, "event"))*time.Minute + time.Duration(len(m.rows))*time.Microsecond)}
			r.ref = fmt.Sprintf("r1e-%d-%d@r1#1", round, len(m.rows))
			if r.pred == "status" {
				r.val = txt(rapid.SampledFrom([]string{"open", "shipped", "closed"}).Draw(rt, "text"))
			} else {
				r.val = num(float64(rapid.IntRange(0, 9).Draw(rt, "num")))
			}
			id := fmt.Sprintf("%s-ev-%d-%d", ns, round, len(m.rows))
			e.observe(ns, r.entity, r.pred, r.val, r.eventAt, e.evidence(ns, id, r.source, []string{"ops"}, m.bounds[learned]), r.ref, nil)
			evOf[len(m.rows)] = id
			m.rows = append(m.rows, r)
		case k == 2 && len(live) > 0:
			i := rapid.SampledFrom(live).Draw(rt, "retire")
			reason := rapid.SampledFrom([]string{domain.RetireSuperseded, domain.RetireSourceDeleted}).Draw(rt, "reason")
			e.retire(ns, m.rows[i].ref, reason)
			m.rets[m.rows[i].ref] = append(m.rets[m.rows[i].ref], r1Ret{op, "retire", reason})
		case k == 3 && len(retired) > 0:
			i := rapid.SampledFrom(retired).Draw(rt, "reinstate")
			reason, _ := m.retiredNow(m.rows[i].ref)
			e.reinstate(ns, m.rows[i].ref)
			m.rets[m.rows[i].ref] = append(m.rets[m.rows[i].ref], r1Ret{op, "reinstate", reason})
		case len(live) > 0: // mapping repair under revision 2
			i := rapid.SampledFrom(live).Draw(rt, "repair")
			old := m.rows[i]
			r := old
			r.op, r.repairs = op, i
			r.ref = fmt.Sprintf("r1e-%d-%d@r2#1", round, len(m.rows))
			r.eventAt = old.eventAt.Add(500 * time.Microsecond)
			if r.pred == "status" {
				r.val = txt("repaired")
			} else {
				r.val = num(old.val.Number + 100)
			}
			id := fmt.Sprintf("%s-ev-%d-%d", ns, round, len(m.rows))
			e.observe(ns, r.entity, r.pred, r.val, r.eventAt, e.evidence(ns, id, r.source, []string{"ops"}, m.bounds[old.learned]), r.ref, nil)
			evOf[len(m.rows)] = id
			m.rows = append(m.rows, r)
			e.retire(ns, old.ref, domain.RetireSuperseded)
			m.rets[old.ref] = append(m.rets[old.ref], r1Ret{op, "retire", domain.RetireSuperseded})
		}
		m.bounds = append(m.bounds, e.boundary())
	}

	// The erase: a random part of the evidence, through the real store.
	erased := map[int]bool{}
	var docs, refs []string
	for i := range m.rows {
		if rapid.Bool().Draw(rt, "erase") {
			erased[i] = true
			docs = append(docs, evOf[i])
			refs = append(refs, m.rows[i].ref)
		}
	}
	if len(docs) > 0 {
		store := postgres.NewPgErasureStore(postgres.NewPgDocumentLifecycle(postgres.NewPgKnowledgeStore(e.pool, e.onto)))
		rec, err := store.Erase(e.ctx, domain.ErasureRequest{Principal: "r1-operator", PrincipalKind: domain.ErasureByOperator,
			Reason: domain.ErasureReasonCompliance, Selector: domain.ErasureSelector{DocumentIDs: docs}})
		if err != nil {
			rt.Fatalf("erase %v: %v", docs, err)
		}
		_, _ = e.pool.Exec(bg, `DELETE FROM memory_erasures WHERE request_id = $1`, rec.RequestID) // test-only: lets a later round erase again
		var left int
		// Keyed on the identity's parts (ADR-0147 D17), rendered back to the ref.
		const retiredRef = `base_ref || CASE WHEN mapping_revision > 0 THEN '@r' || mapping_revision || COALESCE('#' || COALESCE(NULLIF(encode(source_revision_key, 'hex'), ''), NULLIF(source_revision_text, '')), '') ELSE '' END`
		if err := e.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM typed_row_retirement_log WHERE namespace_id = $1 AND `+retiredRef+` = ANY($2))
			+ (SELECT count(*) FROM typed_row_retirements WHERE namespace_id = $1 AND `+retiredRef+` = ANY($2))`, ns, refs).Scan(&left); err != nil || left != 0 {
			rt.Fatalf("the retirement state/log kept %d rows of erased typed rows (%v)", left, err)
		}
	}
	survivors := &r1Model{rets: m.rets, bounds: m.bounds}
	for i, r := range m.rows {
		if !erased[i] {
			survivors.rows = append(survivors.rows, r)
		}
	}

	spec, _ := e.onto.KindsFor(ns).Spec(aoOrder)
	samples := []int{0, len(m.bounds) - 1}
	for s := 0; s < 3; s++ {
		samples = append(samples, rapid.IntRange(0, len(m.bounds)-1).Draw(rt, "sample"))
	}
	// The reads are independent: they run on readWorkers goroutines and the
	// first failure in this (sample, view, entity) order fails the round
	// (ENG-2444: the round trips, not the writes, were the cost).
	var jobs []func() string
	for _, j := range samples {
		for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
			at := m.bounds[j]
			wantE, wantFound := map[string][]string{}, map[string]bool{}
			for _, ent := range r1Entities {
				want := objects.Current(spec, survivors.cands(view, j, ent))
				var wantErased []string
				for i, r := range m.rows {
					if erased[i] && r.entity == ent && r.learned <= j && (view == domain.ObjectViewReconstructed || r.op <= j) {
						wantErased = append(wantErased, "observation|"+r.pred+"|"+r.source)
					}
				}
				sort.Strings(wantErased)
				wantE[ent], wantFound[ent] = wantErased, len(want.Props) > 0 || len(wantErased) > 0
				jobs = append(jobs, func() string {
					v, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, ent, domain.ObjectAsOf{At: at, View: view})
					if len(want.Props) == 0 && len(wantErased) == 0 {
						if !errors.Is(err, domain.ErrObjectNotFound) {
							return fmt.Sprintf("%s @%d %s: nothing at T and nothing erased, want not found, got %v (%s)", view, j, ent, err, norm(v, ns))
						}
						return ""
					}
					if err != nil {
						return fmt.Sprintf("%s @%d %s: %v", view, j, ent, err)
					}
					got := map[string]string{}
					for _, p := range v.Properties {
						got[p.Property] = renderValue(p.Value) + "|" + p.Source + "|" + p.At.Format(time.RFC3339Nano)
					}
					exp := map[string]string{}
					for name, p := range want.Props {
						exp[name] = renderValue(p.Value) + "|" + p.Source + "|" + p.At.Format(time.RFC3339Nano)
					}
					if !reflect.DeepEqual(got, exp) {
						return fmt.Sprintf("%s @%d %s: as-of properties %v, replay of the surviving rows %v", view, j, ent, got, exp)
					}
					var gotErased []string
					for _, in := range v.ErasedInputs {
						if in.ErasedAt.IsZero() || in.AppliedAt.IsZero() {
							return fmt.Sprintf("an erased input without its clocks: %+v", in)
						}
						gotErased = append(gotErased, in.Kind+"|"+in.Property+"|"+in.Source)
					}
					sort.Strings(gotErased)
					if !reflect.DeepEqual(gotErased, wantErased) {
						return fmt.Sprintf("%s @%d %s: erased inputs %v, want %v", view, j, ent, gotErased, wantErased)
					}
					return ""
				})
			}
			// ENG-2438: the batched read (BatchAsOf) and the bounded as-of
			// list report the same erased inputs as the point read; a pair
			// whose every input was erased is found with only the report.
			jobs = append(jobs, func() string {
				pairs := make([]domain.ObjectAsOfPair, len(r1Entities))
				for i, ent := range r1Entities {
					pairs[i] = domain.ObjectAsOfPair{EntityID: ent, At: at}
				}
				res, err := e.reader.Batch(e.ctx, domain.ScopeMaintenance, domain.ObjectsBatchRequest{Namespace: ns, View: view, Pairs: pairs})
				if err != nil {
					return fmt.Sprintf("%s @%d batch: %v", view, j, err)
				}
				for _, it := range res.Items {
					if it.Found != wantFound[it.EntityID] {
						return fmt.Sprintf("%s @%d %s: batch found %v, want %v", view, j, it.EntityID, it.Found, wantFound[it.EntityID])
					}
					if got := erasedKeys(it.ErasedInputs); !reflect.DeepEqual(got, wantE[it.EntityID]) {
						return fmt.Sprintf("%s @%d %s: batch erased inputs %v, want %v", view, j, it.EntityID, got, wantE[it.EntityID])
					}
				}
				list, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder,
					AsOf: &domain.ObjectAsOf{At: at, View: view, Entities: r1Entities}})
				if err != nil {
					return fmt.Sprintf("%s @%d list: %v", view, j, err)
				}
				for _, row := range list.Rows {
					if got := erasedKeys(row.ErasedInputs); !reflect.DeepEqual(got, wantE[row.EntityID]) {
						return fmt.Sprintf("%s @%d %s: list row erased inputs %v, want %v", view, j, row.EntityID, got, wantE[row.EntityID])
					}
				}
				return ""
			})
		}
	}
	if msg := parallel(jobs); msg != "" {
		rt.Fatal(msg)
	}
}

// erasedKeys renders erased inputs as sorted "kind|property|source" keys (nil
// for none), the form runR1Erasure's model predicts.
func erasedKeys(ins []domain.ObjectErasedInput) []string {
	var out []string
	for _, in := range ins {
		out = append(out, in.Kind+"|"+in.Property+"|"+in.Source)
	}
	sort.Strings(out)
	return out
}
