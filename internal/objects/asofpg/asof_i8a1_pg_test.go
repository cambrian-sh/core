package asofpg_test

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
)

// aoReader is the A1 / I8 reader: it may read rows tagged public only.
var aoReader = &domain.TagPredicate{AnyOfClauses: [][]string{{"public"}}}

// ── I8: the batched point-in-time read equals point reads ───────────────────

// i8Workers: I8's writers and point readers. I8 is the package's long pole
// (2,000 objects written, 2 × 10,000 point reads), so it gets twice the
// goroutines and connections of the other as-of tests (ENG-2444).
const i8Workers = 2 * readWorkers

// i8Hidden is the classification of one I8 evidence row: a fifth of the
// evidence, chosen by a hash of its id, is hidden from aoReader. A hash and
// not a shared random stream, so the rows can be written in any order.
func i8Hidden(id string) []string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id)) // hash.Hash.Write never fails
	if h.Sum32()%5 == 0 {
		return []string{"hr"}
	}
	return []string{"public"}
}

// goTB is the testing.TB of an I8 writer goroutine: t.Fatal is only legal on
// the test goroutine, so a writer records its first failure and stops its
// goroutine; the phase then fails the test with it.
type goTB struct {
	testing.TB
	mu    *sync.Mutex
	first *string
}

func (g goTB) Helper() {}
func (g goTB) Fatal(args ...any) {
	g.fail(fmt.Sprint(args...))
}
func (g goTB) Fatalf(format string, args ...any) {
	g.fail(fmt.Sprintf(format, args...))
}
func (g goTB) fail(msg string) {
	g.mu.Lock()
	if *g.first == "" {
		*g.first = msg
	}
	g.mu.Unlock()
	runtime.Goexit()
}

func runI8(t *testing.T, objectsN, pairsN int) {
	ns := "ao-i8"
	e := newAOEnvConns(t, i8Workers, ns)
	started := time.Now() // phase times are logged: they are what ENG-2444 profiled
	rng := rand.New(rand.NewPCG(8, 2026))
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ents := make([]string, objectsN)
	refs := map[string]string{}         // entity -> its status ref
	seriesEntities := map[string]bool{} // entities with series points (phase 2)
	for i := range ents {
		ents[i] = fmt.Sprintf("%s/O-%05d", aoOrder, i)
		refs[ents[i]] = fmt.Sprintf("i8-%d@r1#1", i)
		if i%10 == 0 {
			seriesEntities[ents[i]] = true
		}
	}
	// ev writes one evidence row; slot names it uniquely within the history.
	ev := func(w *aoEnv, slot, source string, learned time.Time) domain.EvidenceID {
		id := fmt.Sprintf("%s-ev-%s", ns, slot)
		return w.evidence(ns, id, source, i8Hidden(id), learned)
	}
	// phase writes every object's part of one phase. Objects are independent
	// (each object's writes keep their order), so they are written by
	// i8Workers goroutines; the boundary after a phase follows all of them.
	// Commit round trips made the sequential history the minute-long half of
	// this test (ENG-2444).
	phase := func(body func(w *aoEnv, i int, ent string)) {
		t.Helper()
		var mu sync.Mutex
		var first string
		next := make(chan int)
		var wg sync.WaitGroup
		for k := 0; k < i8Workers; k++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := *e
				w.t = goTB{TB: t, mu: &mu, first: &first}
				for i := range next {
					body(&w, i, ents[i])
				}
			}()
		}
		for i := range ents {
			next <- i
		}
		close(next)
		wg.Wait()
		if first != "" {
			t.Fatal(first)
		}
	}
	bounds := []time.Time{e.boundary()}
	// Phase 1: a status from erp for every object.
	phase(func(w *aoEnv, i int, ent string) {
		w.observe(ns, ent, "status", txt([]string{"open", "picking", "shipped"}[i%3]), base.Add(time.Duration(i)*time.Second), ev(w, fmt.Sprintf("1-%d", i), "erp", bounds[0]), refs[ent], nil)
	})
	bounds = append(bounds, e.boundary())
	// Phase 2: a disagreeing status and a qty from crm for half; a few series points.
	phase(func(w *aoEnv, i int, ent string) {
		if i%2 == 0 {
			w.observe(ns, ent, "status", txt("closed"), base.Add(time.Hour+time.Duration(i)*time.Second), ev(w, fmt.Sprintf("2c-%d", i), "crm", bounds[1]), fmt.Sprintf("i8c-%d@r1#1", i), nil)
			w.observe(ns, ent, "qty", num(float64(i%17)), base.Add(time.Duration(i)*time.Second), ev(w, fmt.Sprintf("2q-%d", i), "crm", bounds[0]), fmt.Sprintf("i8q-%d@r1#1", i), nil)
		}
		if seriesEntities[ent] {
			for k := 0; k < 4; k++ {
				w.observe(ns, ent, "temp", num(float64(20+k+i%3)), base.Add(time.Duration(k)*time.Hour), ev(w, fmt.Sprintf("2t-%d-%d", i, k), "plc", bounds[1]), fmt.Sprintf("i8t-%d-%d", i, k), nil)
			}
		}
	})
	bounds = append(bounds, e.boundary())
	// Phase 3: retirements (both reasons) and repairs under mapping rev 2;
	// links confirmed; events with roles.
	cust := aoCust + "/C-1"
	phase(func(w *aoEnv, i int, ent string) {
		switch i % 7 {
		case 0:
			w.retire(ns, refs[ent], domain.RetireSourceDeleted)
		case 1:
			nref := fmt.Sprintf("i8-%d@r2#1", i)
			w.observe(ns, ent, "status", txt("repaired"), base.Add(time.Duration(i)*time.Second+time.Millisecond), ev(w, fmt.Sprintf("3r-%d", i), "erp", bounds[0]), nref, nil)
			w.retire(ns, refs[ent], domain.RetireSuperseded)
		}
		if i%6 == 0 {
			w.link(ns, fmt.Sprintf("%s-lnk-%d", ns, i), ent, cust, ev(w, fmt.Sprintf("3l-%d", i), "erp", bounds[2]), fmt.Sprintf("lnk-%d", i))
		}
		if i%9 == 0 {
			if _, _, err := w.events.RecordEvent(w.ctx, domain.Event{NamespaceID: ns, Type: "shipment", OccurredAt: base.Add(time.Duration(i) * time.Second),
				EvidenceID: ev(w, fmt.Sprintf("3e-%d", i), "wms", bounds[2]), SourceRef: fmt.Sprintf("i8e-%d", i),
				Roles: []domain.EventRole{{Role: "shipped", EntityID: ent}, {Role: "to", EntityID: cust}}}); err != nil {
				w.t.Fatal(err)
			}
		}
	})
	bounds = append(bounds, e.boundary())
	// Phase 4: reinstatements, link retractions.
	phase(func(w *aoEnv, i int, ent string) {
		if i%14 == 0 {
			w.reinstate(ns, refs[ent])
		}
		if i%12 == 0 {
			w.retractLink(ns, fmt.Sprintf("%s-lnk-%d", ns, i))
		}
	})
	bounds = append(bounds, e.boundary())

	t.Logf("I8: history over %d objects written in %v", objectsN, time.Since(started).Round(time.Millisecond))
	span := bounds[len(bounds)-1].Sub(bounds[0])
	pairs := make([]domain.ObjectAsOfPair, pairsN)
	for i := range pairs {
		ent := ents[rng.IntN(len(ents))]
		if i%997 == 0 {
			ent = aoOrder + "/never-minted"
		}
		pairs[i] = domain.ObjectAsOfPair{EntityID: ent, At: bounds[0].Add(time.Duration(rng.Int64N(int64(span) + 1)))}
	}
	series := []domain.ObjectSeriesSpec{{Property: "temp", Window: domain.ObjectSeriesWindow{LastN: 3}}, {Property: "temp", Window: domain.ObjectSeriesWindow{LastDuration: 2 * time.Hour}}}
	// All three views (ADR-0161 revision 7 extends I8 to `known`).
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown} {
		req := domain.ObjectsBatchRequest{Namespace: ns, View: view, Pairs: pairs, EventWindow: 30 * 24 * time.Hour, Series: series}
		var items []domain.ObjectsBatchItem
		pages := 0
		for {
			res, err := e.reader.Batch(e.ctx, aoReader, req)
			if err != nil {
				t.Fatalf("%s: batch page %d: %v", view, pages, err)
			}
			pages++
			items = append(items, res.Items...)
			if res.NextPageToken == "" {
				break
			}
			if pages == 1 { // a token is bound to the request: another view is refused
				other := req
				other.View = map[string]string{domain.ObjectViewObserved: domain.ObjectViewReconstructed, domain.ObjectViewReconstructed: domain.ObjectViewKnown,
					domain.ObjectViewKnown: domain.ObjectViewObserved}[view]
				other.PageToken = res.NextPageToken
				if _, err := e.reader.Batch(e.ctx, aoReader, other); !errors.Is(err, domain.ErrObjectsInvalid) {
					t.Fatalf("a page token minted under view %s must be refused under another: %v", view, err)
				}
			}
			req.PageToken = res.NextPageToken
		}
		if len(items) != len(pairs) {
			t.Fatalf("%s: %d items for %d pairs (pages %d): a pair lost or duplicated across pages", view, len(items), len(pairs), pages)
		}
		if want := (len(pairs) + domain.ObjectsBatchDefaultPageSize - 1) / domain.ObjectsBatchDefaultPageSize; pages != want {
			t.Errorf("%s: %d pages, want %d at the declared page size", view, pages, want)
		}
		t.Logf("I8 %s: %d pairs batched in %d pages, %v", view, len(pairs), pages, time.Since(started).Round(time.Millisecond))
		// Every item equals the point read of its pair, under the same scope.
		var mu sync.Mutex
		var fails []string
		var wg sync.WaitGroup
		work := make(chan int)
		for w := 0; w < i8Workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range work {
					if msg := i8Compare(e, ns, view, pairs[i], items[i], series, seriesEntities); msg != "" {
						mu.Lock()
						fails = append(fails, msg)
						mu.Unlock()
					}
				}
			}()
		}
		for i := range pairs {
			work <- i
		}
		close(work)
		wg.Wait()
		t.Logf("I8 %s: point reads compared, %v", view, time.Since(started).Round(time.Millisecond))
		if len(fails) > 0 {
			sort.Strings(fails)
			t.Fatalf("%s: %d of %d batch items differ from point reads; first: %s", view, len(fails), len(pairs), fails[0])
		}
	}
	// Over the size limit: refused naming the limit.
	over := make([]domain.ObjectAsOfPair, domain.ObjectsBatchMaxPairs+1)
	for i := range over {
		over[i] = pairs[i%len(pairs)]
	}
	_, err := e.reader.Batch(e.ctx, aoReader, domain.ObjectsBatchRequest{Namespace: ns, View: domain.ObjectViewObserved, Pairs: over})
	if !errors.Is(err, domain.ErrObjectsInvalid) || !strings.Contains(err.Error(), fmt.Sprint(domain.ObjectsBatchMaxPairs)) {
		t.Fatalf("a batch over the size limit must be refused naming it: %v", err)
	}
}

// i8Compare compares one batch item with the point reads of its pair.
func i8Compare(e *aoEnv, ns, view string, p domain.ObjectAsOfPair, it domain.ObjectsBatchItem, series []domain.ObjectSeriesSpec, seriesEntities map[string]bool) string {
	v, err := e.reader.GetAsOf(e.ctx, aoReader, ns, p.EntityID, domain.ObjectAsOf{At: p.At, View: view})
	if errors.Is(err, domain.ErrObjectNotFound) {
		if it.Found {
			return fmt.Sprintf("%s @%s: batch found, point read not found", p.EntityID, p.At)
		}
		return ""
	}
	if err != nil {
		return err.Error()
	}
	if !it.Found {
		return fmt.Sprintf("%s @%s: point read found, batch not", p.EntityID, p.At)
	}
	point := domain.ObjectView{EntityID: v.EntityID, Kind: v.Kind, Properties: v.Properties, Links: v.Links, Aliases: v.Aliases}
	batch := domain.ObjectView{EntityID: it.EntityID, Kind: it.Kind, Properties: it.Properties, Links: it.Links}
	if a, b := norm(point, ""), norm(batch, ""); a != b {
		return fmt.Sprintf("%s @%s:\npoint %s\nbatch %s", p.EntityID, p.At, a, b)
	}
	if !seriesEntities[p.EntityID] {
		// The entity never had a series point: every window is empty, exactly
		// what its point read gives (that read is skipped for speed; the
		// entities with points compare against ReadSeries below).
		for k, s := range it.Series {
			if len(s.Points) != 0 || s.Summary.Points != 0 {
				return fmt.Sprintf("%s: series window %d has points for an entity that never had one", p.EntityID, k)
			}
		}
		return ""
	}
	for k, s := range series {
		r, err := e.reader.Series(e.ctx, aoReader, domain.ObjectSeriesRequest{Namespace: ns, EntityID: p.EntityID, Property: s.Property,
			AsOf: &domain.ObjectAsOf{At: p.At, View: view}, Window: s.Window})
		if err != nil {
			return err.Error()
		}
		if k >= len(it.Series) {
			return fmt.Sprintf("%s: batch has %d series windows", p.EntityID, len(it.Series))
		}
		if a, b := normSeries(r.Series, ""), normSeries(it.Series[k], ""); a != b {
			return fmt.Sprintf("%s @%s series %d:\npoint %s\nbatch %s", p.EntityID, p.At, k, a, b)
		}
	}
	return ""
}

// ── A1: a reader gets exactly what a world without the hidden rows gives ─────

type a1Row struct {
	entity, pred, ref string
	visible           bool
}

// runA1 writes one random history into W and, row by row, its visible part
// into V, and compares every as-of read of W with the same read of V. W and V
// are the round's own namespaces (roundNS), so no earlier round is in them.
func runA1(rt *rapid.T, e *aoEnv, round int) int {
	nsW, nsV := roundNS("ao-a1-w", round), roundNS("ao-a1-v", round)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bounds := []time.Time{e.boundary()}
	var rows []a1Row
	type lk struct {
		id      string
		visible bool
		open    bool
	}
	var links []lk
	cust := aoCust + "/C-1"
	// The customer the link filter tests (visible in both worlds).
	for _, ns := range []string{nsW, nsV} {
		ev := e.evidence(ns, ns+"-cev", "crm", []string{"public"}, bounds[0])
		e.observe(ns, cust, "segment", txt("smb"), base, ev, "a1-cust", nil)
	}
	nOps := rapid.IntRange(3, 8).Draw(rt, "ops")
	for op := 1; op <= nOps; op++ {
		switch k := rapid.IntRange(0, 5).Draw(rt, "op"); {
		case k <= 1 || len(rows) == 0: // a value (status / qty / a series point)
			tags := rapid.SampledFrom([][]string{{"public"}, {"public"}, {"hr"}, {"finance"}, {"public", "finance"}}).Draw(rt, "tags")
			var rowTags []string
			if rapid.IntRange(0, 4).Draw(rt, "rowTagged") == 0 {
				rowTags = []string{"finance"}
			}
			r := a1Row{entity: rapid.SampledFrom(r1Entities).Draw(rt, "entity"), pred: rapid.SampledFrom([]string{"status", "qty", "temp"}).Draw(rt, "pred"),
				ref: fmt.Sprintf("a1-%d-%d@r1#1", round, len(rows))}
			r.visible = typedVisible(aoReader, tags, nil, rowTags)
			src := rapid.SampledFrom([]string{"erp", "crm"}).Draw(rt, "source")
			at := base.Add(time.Duration(rapid.IntRange(0, 300).Draw(rt, "event"))*time.Minute + time.Duration(len(rows))*time.Microsecond)
			var v domain.StatementValue
			if r.pred == "status" {
				v = txt(rapid.SampledFrom([]string{"open", "shipped"}).Draw(rt, "text"))
			} else {
				v = num(float64(rapid.IntRange(0, 9).Draw(rt, "num")))
			}
			learned := rapid.IntRange(0, op-1).Draw(rt, "learned")
			for _, ns := range []string{nsW, nsV} {
				if ns == nsV && !r.visible {
					continue
				}
				ev := e.evidence(ns, fmt.Sprintf("%s-ev-%d", ns, len(rows)), src, tags, bounds[learned])
				e.observe(ns, r.entity, r.pred, v, at, ev, r.ref, rowTags)
			}
			rows = append(rows, r)
		case k == 2: // retire
			r := rows[rapid.IntRange(0, len(rows)-1).Draw(rt, "retire")]
			reason := rapid.SampledFrom([]string{domain.RetireSuperseded, domain.RetireSourceDeleted}).Draw(rt, "reason")
			e.retire(nsW, r.ref, reason)
			if r.visible {
				e.retire(nsV, r.ref, reason)
			}
		case k == 3: // reinstate
			r := rows[rapid.IntRange(0, len(rows)-1).Draw(rt, "reinstate")]
			e.reinstate(nsW, r.ref)
			if r.visible {
				e.reinstate(nsV, r.ref)
			}
		case k == 4: // a link, readable or not
			tags := rapid.SampledFrom([][]string{{"public"}, {"hr"}}).Draw(rt, "ltags")
			l := lk{id: fmt.Sprintf("lnk-%d", len(links)), visible: typedVisible(aoReader, tags, nil, nil), open: true}
			from := rapid.SampledFrom(r1Entities).Draw(rt, "lfrom")
			for _, ns := range []string{nsW, nsV} {
				if ns == nsV && !l.visible {
					continue
				}
				ev := e.evidence(ns, ns+"-"+l.id+"-ev", "erp", tags, bounds[op-1])
				e.link(ns, ns+"-"+l.id, from, cust, ev, l.id)
			}
			links = append(links, l)
		default: // retract a link
			for i := range links {
				if links[i].open {
					e.retractLink(nsW, nsW+"-"+links[i].id)
					if links[i].visible {
						e.retractLink(nsV, nsV+"-"+links[i].id)
					}
					links[i].open = false
					break
				}
			}
		}
		bounds = append(bounds, e.boundary())
	}

	window := &domain.ObjectTimeWindow{From: base, To: base.Add(150 * time.Minute)}
	samples := []int{len(bounds) - 1, rapid.IntRange(0, len(bounds)-1).Draw(rt, "s1")}
	// Every read below is independent: they run on readWorkers goroutines and
	// the first failure in this order fails the round (ENG-2444: the round
	// trips, not the writes, were the cost). Each job compares W with W'.
	var seenN atomic.Int64
	var jobs []func() string
	for _, j := range samples {
		at := bounds[j]
		for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
			same := func(what, w, v string) string {
				w = strings.ReplaceAll(w, nsW+"-", "")
				v = strings.ReplaceAll(v, nsV+"-", "")
				if w != v {
					return fmt.Sprintf("%s %s @%d: the reader sees something a world without the hidden rows does not give:\nW  %s\nW' %s", view, what, j, w, v)
				}
				return ""
			}
			// GetObject as of T (and with an event window).
			for _, win := range []*domain.ObjectTimeWindow{nil, window} {
				for _, ent := range append(append([]string{}, r1Entities...), cust) {
					jobs = append(jobs, func() string {
						a := domain.ObjectAsOf{At: at, View: view, EventWindow: win}
						vw, errW := e.reader.GetAsOf(e.ctx, aoReader, nsW, ent, a)
						vv, errV := e.reader.GetAsOf(e.ctx, aoReader, nsV, ent, a)
						if errors.Is(errW, domain.ErrObjectNotFound) != errors.Is(errV, domain.ErrObjectNotFound) {
							return fmt.Sprintf("%s get %s @%d window=%v: existence differs: W %v, W' %v", view, ent, j, win != nil, errW, errV)
						}
						if errW == nil {
							if msg := same("get "+ent, norm(vw, ""), norm(vv, "")); msg != "" {
								return msg
							}
						}
						// W' holds only rows the reader may read, so there the
						// reader's answer is the unfenced one: a fence that hid
						// everything cannot pass this differential vacuously.
						vm, errM := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, nsV, ent, a)
						if errors.Is(errM, domain.ErrObjectNotFound) != errors.Is(errV, domain.ErrObjectNotFound) {
							return fmt.Sprintf("%s get %s @%d: in W' the reader and the unfenced read disagree on existence: %v / %v", view, ent, j, errV, errM)
						}
						if errM == nil {
							if a, b := norm(vv, ""), norm(vm, ""); a != b {
								return fmt.Sprintf("%s get %s @%d: in W' the reader's answer differs from the unfenced one:\n%s\n%s", view, ent, j, a, b)
							}
							seenN.Add(1)
						}
						return ""
					})
				}
			}
			// Bounded lists: entity set, event window, link filter; and a group.
			queries := map[string]domain.ObjectsQuery{
				"entities": {Kind: aoOrder, AsOf: &domain.ObjectAsOf{At: at, View: view, Entities: r1Entities},
					OrderBy: []domain.ObjectOrder{{Property: "qty", Desc: true}}},
				"window": {Kind: aoOrder, AsOf: &domain.ObjectAsOf{At: at, View: view, EventWindow: window}},
				"links": {Kind: aoOrder, AsOf: &domain.ObjectAsOf{At: at, View: view},
					Links: []domain.ObjectLinkFilter{{Path: []string{aoVerb}, Where: domain.ObjectCondition{Property: "segment", Op: domain.ObjectOpEq, Values: []domain.StatementValue{txt("smb")}}}}},
				"group": {Kind: aoOrder, AsOf: &domain.ObjectAsOf{At: at, View: view, Entities: r1Entities},
					GroupBy: []string{"status"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}, {Fn: domain.ObjectMetricSum, Property: "qty"}}},
			}
			for _, name := range []string{"entities", "window", "links", "group"} {
				q := queries[name]
				jobs = append(jobs, func() string {
					qw, qv := q, q
					qw.Namespace, qv.Namespace = nsW, nsV
					rw, err := e.reader.List(e.ctx, aoReader, qw)
					if err != nil {
						return err.Error()
					}
					rv, err := e.reader.List(e.ctx, aoReader, qv)
					if err != nil {
						return err.Error()
					}
					return same("list "+name, strings.Join(renderRows(rw.Rows), "\n")+strings.Join(renderGroups(rw.Groups), "\n"),
						strings.Join(renderRows(rv.Rows), "\n")+strings.Join(renderGroups(rv.Groups), "\n"))
				})
			}
			// Series reads and window summaries.
			for _, w := range []domain.ObjectSeriesWindow{{LastN: 3}, {LastDuration: 2 * time.Hour}} {
				for _, ent := range r1Entities {
					jobs = append(jobs, func() string {
						req := domain.ObjectSeriesRequest{EntityID: ent, Property: "temp", AsOf: &domain.ObjectAsOf{At: at, View: view}, Window: w}
						rqW, rqV := req, req
						rqW.Namespace, rqV.Namespace = nsW, nsV
						sw, errW := e.reader.Series(e.ctx, aoReader, rqW)
						sv, errV := e.reader.Series(e.ctx, aoReader, rqV)
						if errors.Is(errW, domain.ErrObjectNotFound) != errors.Is(errV, domain.ErrObjectNotFound) {
							return fmt.Sprintf("%s series %s: existence differs: %v / %v", view, ent, errW, errV)
						}
						if errW == nil {
							return same("series "+ent, normSeries(sw.Series, ""), normSeries(sv.Series, ""))
						}
						return ""
					})
				}
			}
			// The batched read.
			jobs = append(jobs, func() string {
				var pairs []domain.ObjectAsOfPair
				for _, ent := range r1Entities {
					pairs = append(pairs, domain.ObjectAsOfPair{EntityID: ent, At: at})
				}
				breq := domain.ObjectsBatchRequest{View: view, Pairs: pairs, EventWindow: 365 * 24 * time.Hour,
					Series: []domain.ObjectSeriesSpec{{Property: "temp", Window: domain.ObjectSeriesWindow{LastN: 5}}}}
				bw, bv := breq, breq
				bw.Namespace, bv.Namespace = nsW, nsV
				resW, err := e.reader.Batch(e.ctx, aoReader, bw)
				if err != nil {
					return err.Error()
				}
				resV, err := e.reader.Batch(e.ctx, aoReader, bv)
				if err != nil {
					return err.Error()
				}
				for i := range resW.Items {
					iw, iv := resW.Items[i], resV.Items[i]
					render := func(it domain.ObjectsBatchItem) string {
						s := fmt.Sprintf("found=%v ", it.Found) + norm(domain.ObjectView{EntityID: it.EntityID, Kind: it.Kind, Properties: it.Properties, Links: it.Links, Series: it.Series}, "")
						for _, ev := range it.Events {
							s += fmt.Sprintf("E %s %s %s\n", ev.EventType, ev.Role, ev.At.Format(time.RFC3339Nano))
						}
						return s
					}
					if msg := same("batch "+iw.EntityID, render(iw), render(iv)); msg != "" {
						return msg
					}
				}
				return ""
			})
		}
	}
	if msg := parallel(jobs); msg != "" {
		rt.Fatal(msg)
	}
	seen := int(seenN.Load())
	return seen
}
