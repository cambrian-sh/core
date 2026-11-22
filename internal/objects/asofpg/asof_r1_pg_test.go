package asofpg_test

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// The R1 replay model (ADR-0161 D5, D6): a pure Go record of what each op did,
// and the two views as the ADR states them, evaluated at op boundaries.

type r1Row struct {
	entity, pred, source, ref string
	val                       domain.StatementValue
	eventAt                   time.Time
	op                        int // applied in op (boundary index)
	learned                   int // learned at boundary index (evidence received then)
	repairs                   int // the row index this one repaired, -1 none
}

type r1Ret struct {
	op           int
	kind, reason string
}

type r1Link struct {
	id, from      string
	op, retracted int // retracted -1 = never
}

type r1Model struct {
	rows   []r1Row
	rets   map[string][]r1Ret
	links  []r1Link
	bounds []time.Time
}

// retiredNow: the ref's current retirement (kind of its last entry) and reason.
func (m *r1Model) lastAt(ref string, j int) (r1Ret, bool) {
	var last r1Ret
	ok := false
	for _, r := range m.rets[ref] {
		if r.op <= j {
			last, ok = r, true
		}
	}
	return last, ok
}

func (m *r1Model) retiredNow(ref string) (string, bool) {
	r, ok := m.lastAt(ref, len(m.bounds))
	if ok && r.kind == "retire" {
		return r.reason, true
	}
	return "", false
}

// cands are the candidates the view admits at boundary j.
func (m *r1Model) cands(view string, j int, entity string) []objects.Candidate {
	var out []objects.Candidate
	for i, r := range m.rows {
		if r.entity != entity {
			continue
		}
		ok := false
		switch view {
		case domain.ObjectViewObserved:
			last, has := m.lastAt(r.ref, j)
			ok = r.op <= j && r.learned <= j && !(has && last.kind == "retire")
		case domain.ObjectViewReconstructed:
			reason, retired := m.retiredNow(r.ref)
			last, has := m.lastAt(r.ref, j)
			ok = r.learned <= j && !(retired && reason == domain.RetireSuperseded) &&
				!(has && last.kind == "retire" && last.reason == domain.RetireSourceDeleted)
		}
		if ok {
			out = append(out, objects.Candidate{Predicate: r.pred, Value: r.val, At: r.eventAt, Source: r.source, ID: fmt.Sprintf("m%06d", i)})
		}
	}
	return out
}

func (m *r1Model) linksAt(j int, entity string) []string {
	var out []string
	for _, l := range m.links {
		if l.from == entity && l.op <= j && (l.retracted < 0 || l.retracted > j) {
			out = append(out, l.id)
		}
	}
	sort.Strings(out)
	return out
}

var r1Entities = []string{aoOrder + "/O-1", aoOrder + "/O-2", aoOrder + "/O-3"}

// runR1 writes one random history into ns, a namespace of its own
// (roundNS), and checks both views at sampled boundaries.
func runR1(rt *rapid.T, e *aoEnv, ns string, round int) {
	m := &r1Model{rets: map[string][]r1Ret{}, bounds: []time.Time{e.boundary()}}
	cust := aoCust + "/C-1"
	nOps := rapid.IntRange(3, 20).Draw(rt, "ops")
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for op := 1; op <= nOps; op++ {
		live := func() []int { // rows whose ref is not retired now
			var out []int
			for i, r := range m.rows {
				if _, ret := m.retiredNow(r.ref); !ret {
					out = append(out, i)
				}
			}
			return out
		}
		retired := func() []int {
			var out []int
			for i, r := range m.rows {
				if _, ret := m.retiredNow(r.ref); ret {
					out = append(out, i)
				}
			}
			return out
		}
		switch k := rapid.IntRange(0, 6).Draw(rt, "op"); {
		case k <= 1 || len(m.rows) == 0: // deliver (a late arrival when learned earlier)
			learned := op - 1
			if rapid.Bool().Draw(rt, "late") {
				learned = rapid.IntRange(0, op-1).Draw(rt, "learned")
			}
			r := r1Row{entity: rapid.SampledFrom(r1Entities).Draw(rt, "entity"), pred: rapid.SampledFrom([]string{"status", "qty"}).Draw(rt, "pred"),
				source: rapid.SampledFrom([]string{"erp", "crm"}).Draw(rt, "source"), op: op, learned: learned, repairs: -1,
				eventAt: base.Add(time.Duration(rapid.IntRange(0, 1000).Draw(rt, "event"))*time.Minute + time.Duration(len(m.rows))*time.Microsecond)}
			r.ref = fmt.Sprintf("r1-%d-%d@r1#1", round, len(m.rows))
			if r.pred == "status" {
				r.val = txt(rapid.SampledFrom([]string{"open", "shipped", "closed"}).Draw(rt, "text"))
			} else {
				r.val = num(float64(rapid.IntRange(0, 9).Draw(rt, "num")))
			}
			ev := e.evidence(ns, fmt.Sprintf("%s-ev-%d", ns, len(m.rows)), r.source, []string{"ops"}, m.bounds[learned])
			e.observe(ns, r.entity, r.pred, r.val, r.eventAt, ev, r.ref, nil)
			m.rows = append(m.rows, r)
		case k == 2 && len(live()) > 0: // retire
			i := rapid.SampledFrom(live()).Draw(rt, "retire")
			reason := rapid.SampledFrom([]string{domain.RetireSuperseded, domain.RetireSourceDeleted}).Draw(rt, "reason")
			e.retire(ns, m.rows[i].ref, reason)
			m.rets[m.rows[i].ref] = append(m.rets[m.rows[i].ref], r1Ret{op, "retire", reason})
		case k == 3 && len(retired()) > 0: // reinstate (restore after delete, rollback)
			i := rapid.SampledFrom(retired()).Draw(rt, "reinstate")
			reason, _ := m.retiredNow(m.rows[i].ref)
			e.reinstate(ns, m.rows[i].ref)
			m.rets[m.rows[i].ref] = append(m.rets[m.rows[i].ref], r1Ret{op, "reinstate", reason})
		case k == 4 && len(live()) > 0: // mapping repair: re-project the same evidence under mapping rev 2
			i := rapid.SampledFrom(live()).Draw(rt, "repair")
			old := m.rows[i]
			r := old
			r.op, r.repairs = op, i
			r.ref = fmt.Sprintf("r1-%d-%d@r2#1", round, len(m.rows))
			r.eventAt = old.eventAt.Add(time.Microsecond * 500)
			if r.pred == "status" {
				r.val = txt("repaired")
			} else {
				r.val = num(old.val.Number + 100)
			}
			ev := e.evidence(ns, fmt.Sprintf("%s-ev-%d", ns, len(m.rows)), r.source, []string{"ops"}, m.bounds[old.learned])
			e.observe(ns, r.entity, r.pred, r.val, r.eventAt, ev, r.ref, nil)
			m.rows = append(m.rows, r)
			e.retire(ns, old.ref, domain.RetireSuperseded)
			m.rets[old.ref] = append(m.rets[old.ref], r1Ret{op, "retire", domain.RetireSuperseded})
		case k == 5: // link confirm
			id := fmt.Sprintf("%s-lnk-%d", ns, len(m.links))
			from := rapid.SampledFrom(r1Entities).Draw(rt, "linkFrom")
			ev := e.evidence(ns, id+"-ev", "erp", []string{"ops"}, m.bounds[op-1])
			e.link(ns, id, from, cust, ev, id)
			m.links = append(m.links, r1Link{id: id, from: from, op: op, retracted: -1})
		default: // link retraction
			var open []int
			for i, l := range m.links {
				if l.retracted < 0 {
					open = append(open, i)
				}
			}
			if len(open) > 0 { // otherwise a no-op: the boundary still advances
				i := rapid.SampledFrom(open).Draw(rt, "retract")
				e.retractLink(ns, m.links[i].id)
				m.links[i].retracted = op
			}
		}
		m.bounds = append(m.bounds, e.boundary())
	}

	spec, _ := e.onto.KindsFor(ns).Spec(aoOrder)
	samples := []int{0, len(m.bounds) - 1}
	for s := 0; s < 4; s++ {
		samples = append(samples, rapid.IntRange(0, len(m.bounds)-1).Draw(rt, "sample"))
	}
	// The reads are independent: they run on readWorkers goroutines and the
	// first failure in this (sample, view, entity, list) order fails the round
	// (ENG-2444: the round trips, not the writes, were the cost).
	type group struct {
		j      int
		view   string
		found  []bool // per r1Entities index: the point read found it
		listed []string
	}
	var groups []*group
	var jobs []func() string
	for _, j := range samples {
		for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
			at := m.bounds[j]
			g := &group{j: j, view: view, found: make([]bool, len(r1Entities))}
			groups = append(groups, g)
			for ei, ent := range r1Entities {
				want := objects.Current(spec, m.cands(view, j, ent))
				wantLinks := m.linksAt(j, ent)
				jobs = append(jobs, func() string {
					v, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, ent, domain.ObjectAsOf{At: at, View: view})
					if len(want.Props) == 0 && len(wantLinks) == 0 {
						if !errors.Is(err, domain.ErrObjectNotFound) {
							return fmt.Sprintf("%s @%d %s: nothing at T, want not found, got %v (%s)", view, j, ent, err, norm(v, ns))
						}
						return ""
					}
					if err != nil {
						return fmt.Sprintf("%s @%d %s: %v", view, j, ent, err)
					}
					g.found[ei] = true
					got := map[string]string{}
					for _, p := range v.Properties {
						got[p.Property] = renderValue(p.Value) + "|" + p.Source + "|" + p.At.Format(time.RFC3339Nano)
					}
					exp := map[string]string{}
					for name, p := range want.Props {
						exp[name] = renderValue(p.Value) + "|" + p.Source + "|" + p.At.Format(time.RFC3339Nano)
					}
					if !reflect.DeepEqual(got, exp) {
						return fmt.Sprintf("%s @%d %s: as-of properties %v, replay %v", view, j, ent, got, exp)
					}
					var gotLinks []string
					for _, l := range v.Links {
						gotLinks = append(gotLinks, l.LinkID)
					}
					sort.Strings(gotLinks)
					if !reflect.DeepEqual(gotLinks, wantLinks) {
						return fmt.Sprintf("%s @%d %s: as-of links %v, replay %v", view, j, ent, gotLinks, wantLinks)
					}
					if v.AsOf == nil || v.AsOf.View != view || !v.AsOf.At.Equal(at) {
						return fmt.Sprintf("the answer states its view and time: %+v", v.AsOf)
					}
					return ""
				})
			}
			// The bounded list agrees with the point reads per entity (compared below).
			jobs = append(jobs, func() string {
				res, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder,
					AsOf: &domain.ObjectAsOf{At: at, View: view, Entities: r1Entities}})
				if err != nil {
					return err.Error()
				}
				for _, row := range res.Rows {
					g.listed = append(g.listed, row.EntityID)
				}
				return ""
			})
		}
	}
	if msg := parallel(jobs); msg != "" {
		rt.Fatal(msg)
	}
	for _, g := range groups {
		var found []string
		for ei, ok := range g.found {
			if ok {
				found = append(found, r1Entities[ei])
			}
		}
		if !reflect.DeepEqual(g.listed, found) {
			rt.Fatalf("%s @%d: as-of list %v, point reads found %v", g.view, g.j, g.listed, found)
		}
	}
}
