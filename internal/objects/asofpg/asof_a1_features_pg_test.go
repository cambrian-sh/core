package asofpg_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// ADR-0161 A1 for the reads the M1 feature tickets added (ENG-2490):
// measurement context (D4), characteristic evaluations (D3), history
// coverage (D7) and decimal values and sums (D2). Same differential as the
// as-of subtest (runA1): world W holds every row, W' only the rows the reader
// may read, written op by op beside W; every read of W as the reader equals the
// same read of W', and in W' the reader's answer equals the unfenced one, so a
// fence that hid everything cannot pass vacuously.

const aoPart = "aopart"

var a1fEntities = []string{aoPart + "/P-1", aoPart + "/P-2", aoPart + "/P-3"}

func aoPartDoc() domain.OntologyDoc {
	add := domain.Aggregation{Class: domain.AggregationAdditive}
	return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: aoPart, Table: true, Predicates: map[string]domain.ValueSpec{
		"diameter": {Type: "number"},
		"amount":   {Type: domain.ValueTypeDecimal, Aggregation: &add},
		"grade":    {Type: "text"},
	}}}}
}

// The A1 features. Each subtest writes the same kind of random history and
// compares the reads that show its feature.
const (
	a1fMeasurement = "measurement"
	a1fConformance = "conformance"
	a1fCoverage    = "coverage"
	a1fDecimal     = "decimal"
)

type a1fEnv struct {
	*aoEnv
	feature    string
	nsW, nsV   string
	src        string // source id prefix, unique per feature (coverage rows are global per kind)
	conf       *postgres.PgConformanceStore
	cov        *postgres.PgSourceCoverageStore
	plane      *postgres.PgQueryPlane
	planeClean func()
}

func newA1FEnv(t *testing.T, feature string) *a1fEnv {
	t.Helper()
	nsW, nsV := "ao-a1"+feature[:3]+"-w", "ao-a1"+feature[:3]+"-v"
	e := &a1fEnv{aoEnv: newAOEnvDoc(t, readWorkers, aoPartDoc(), []string{"objects_" + aoPart}, nsW, nsV),
		feature: feature, nsW: nsW, nsV: nsV, src: "a1" + feature[:3]}
	e.conf = postgres.NewPgConformanceStore(e.pool)
	e.cov = postgres.NewPgSourceCoverageStore(e.pool)
	e.plane = postgres.NewPgQueryPlane(e.pool, e.events, nil, nil, nil, nil, nil)
	// The query plane reads the default namespace only: the measurement
	// subtest writes its plane copies there, under entity ids and refs of
	// its own, and removes exactly those.
	planePrefix := e.src + "q-"
	e.planeClean = func() {
		bg := e.ctx
		for _, q := range []string{
			`DELETE FROM observations WHERE namespace_id = 'default' AND entity_id LIKE $1`,
			`DELETE FROM objects_` + aoPart + ` WHERE namespace_id = 'default' AND entity_id LIKE $1`,
			`DELETE FROM entities WHERE namespace_id = 'default' AND id LIKE $1`,
		} {
			_, _ = e.pool.Exec(bg, q, aoPart+"/"+planePrefix+"%") // best-effort cleanup of this test's plane copies
		}
		_, _ = e.pool.Exec(bg, `DELETE FROM evidence WHERE namespace_id = 'default' AND source_key LIKE $1`, planePrefix+"%") // best-effort, as above
	}
	clean := func() {
		for _, ns := range []string{nsW, nsV} {
			_, _ = e.pool.Exec(e.ctx, `DELETE FROM conformance_evaluations WHERE `+inRounds, ns) // best-effort cleanup of the test namespace and its rounds
			_, _ = e.pool.Exec(e.ctx, `DELETE FROM characteristics WHERE `+inRounds, ns)         // best-effort, as above
		}
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM source_history_coverage WHERE source_id LIKE $1`, e.src+"-%") // best-effort, as above
		e.planeClean()
	}
	clean()
	t.Cleanup(clean)
	return e
}

func (e *a1fEnv) characteristic(ns string) domain.Characteristic {
	e.t.Helper()
	c, err := e.conf.RecordCharacteristic(e.ctx, domain.Characteristic{Namespace: ns, Kind: aoPart, Property: "diameter",
		Name: "aopart.diameter", Level: domain.LevelDefault, LSL: "2", USL: "7", RecordedBy: "test"})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *a1fEnv) evaluate(ns string, c domain.Characteristic, entity, ref string, ev domain.EvidenceID, n int, at time.Time, rejudge bool) {
	e.t.Helper()
	v := num(float64(n))
	ce := domain.ConformanceEvaluation{Namespace: ns, EntityID: entity, Kind: aoPart, Property: "diameter",
		ObservationRef: ref, EvidenceID: ev, Value: fmt.Sprint(n), ObservedAt: at,
		// The database clock, like every boundary the as-of reads compare it
		// with: the store would stamp the host clock, which may run ahead.
		EvaluatedAt: e.boundary()}
	if rejudge {
		prev, err := e.conf.Evaluations(e.ctx, ns, ref)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(prev) == 0 {
			return
		}
		ce.Verdict, ce.Supersedes = domain.VerdictNotApplicable, prev[len(prev)-1].ID
	} else {
		verdict, err := c.Judge(v)
		if err != nil {
			e.t.Fatal(err)
		}
		ce.Verdict, ce.Characteristic = verdict, c.Ref()
	}
	if _, err := e.conf.RecordEvaluation(e.ctx, ce); err != nil {
		e.t.Fatal(err)
	}
}

type a1fRow struct {
	entity, pred, ref string
	n                 int
	at                time.Time
	visible           bool
	ev                map[string]domain.EvidenceID
}

// a1fCounts are what the compared reads showed in W' to the reader, so a
// subtest fails when its feature never reached the comparison.
type a1fCounts struct{ measured, judged, preconn, decimals atomic.Int64 }

func (c *a1fCounts) see(v domain.ObjectView) {
	for _, p := range v.Properties {
		if p.Measurement != nil {
			c.measured.Add(1)
		}
		if p.Conformance != nil {
			c.judged.Add(1)
		}
		if p.PreConnectionLastValue {
			c.preconn.Add(1)
		}
		if p.Value.Type == domain.ValueTypeDecimal {
			c.decimals.Add(1)
		}
	}
}

// normF is norm plus the feature fields of each property.
func normF(v domain.ObjectView) string {
	strip := func(s string) string { return fixtureEvidenceName(s) }
	var sb strings.Builder
	sb.WriteString(norm(v, ""))
	for _, p := range v.Properties {
		if m := p.Measurement; m != nil {
			b, _ := json.Marshal(m) // a plain struct of strings and numbers: Marshal cannot fail
			fmt.Fprintf(&sb, "M %s %s\n", p.Property, b)
		}
		if c := p.Conformance; c != nil {
			var in []string
			for k, x := range c.Inputs {
				in = append(in, k+"="+x)
			}
			sort.Strings(in)
			fmt.Fprintf(&sb, "C %s %s %s v%d ref=%s ev=%s value=%s at=%s superseding=%v inputs=%v\n", p.Property, c.Verdict,
				c.Characteristic.Label, c.Characteristic.Version, c.ObservationRef, strip(string(c.EvidenceID)), c.Value,
				c.ObservedAt.Format(time.RFC3339Nano), c.Supersedes != "", in)
		}
	}
	return sb.String()
}

// runA1F writes one random history into W and its visible part into W', and
// compares the feature's reads of the two. It returns nothing; the counts
// collect what the reader saw. W and W' are the round's own namespaces
// (roundNS) and the plane copies carry the round in their entity ids and
// evidence names, so nothing of an earlier round is read and nothing is
// wiped between rounds; newA1FEnv cleans all rounds once, before and after.
func runA1F(rt *rapid.T, e *a1fEnv, round int, counts *a1fCounts) {
	nsW, nsV := roundNS(e.nsW, round), roundNS(e.nsV, round)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bounds := []time.Time{e.boundary()}
	chr := map[string]domain.Characteristic{}
	if e.feature == a1fConformance {
		for _, ns := range []string{nsW, nsV} {
			chr[ns] = e.characteristic(ns)
		}
	}
	// The plane copies (measurement only): W's and W''s rows in the default
	// namespace under entity ids of their own.
	planeEntity := func(world, ent string) string {
		return strings.Replace(ent, aoPart+"/", fmt.Sprintf("%s/%sq-%s-%d-", aoPart, e.src, world, round), 1)
	}
	var rows []a1fRow
	// visibleEv: whether the reader may read the row behind each of W's
	// evidence names (the current reads' oracle, below).
	visibleEv := map[string]bool{}
	nOps := rapid.IntRange(3, 8).Draw(rt, "ops")
	for op := 1; op <= nOps; op++ {
		switch k := rapid.IntRange(0, 5).Draw(rt, "op"); {
		case k <= 2 || len(rows) == 0: // a value
			tags := rapid.SampledFrom([][]string{{"public"}, {"public"}, {"hr"}, {"finance"}, {"public", "finance"}}).Draw(rt, "tags")
			var rowTags []string
			if rapid.IntRange(0, 4).Draw(rt, "rowTagged") == 0 {
				rowTags = []string{"finance"}
			}
			pred := "diameter"
			switch e.feature {
			case a1fDecimal:
				pred = rapid.SampledFrom([]string{"amount", "amount", "grade"}).Draw(rt, "pred")
			case a1fCoverage:
				pred = rapid.SampledFrom([]string{"diameter", "amount", "grade"}).Draw(rt, "pred")
			}
			r := a1fRow{entity: rapid.SampledFrom(a1fEntities).Draw(rt, "entity"), pred: pred,
				ref: fmt.Sprintf("a1f-%d-%d@r1#1", round, len(rows)), ev: map[string]domain.EvidenceID{}}
			r.visible = typedVisible(aoReader, tags, nil, rowTags)
			src := e.src + "-" + rapid.SampledFrom([]string{"erp", "crm"}).Draw(rt, "source")
			r.at = base.Add(time.Duration(rapid.IntRange(0, 300).Draw(rt, "event"))*time.Minute + time.Duration(len(rows))*time.Microsecond)
			r.n = rapid.IntRange(0, 9).Draw(rt, "num")
			var v domain.StatementValue
			switch pred {
			case "diameter":
				v = num(float64(r.n))
			case "amount":
				v = domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: fmt.Sprintf("%d.%02d", r.n, rapid.IntRange(0, 99).Draw(rt, "cents"))}
			default:
				v = txt(rapid.SampledFrom([]string{"A", "B"}).Draw(rt, "grade"))
			}
			var m *domain.MeasurementContext
			if pred == "diameter" && rapid.IntRange(0, 3).Draw(rt, "measured") > 0 {
				m = &domain.MeasurementContext{Instrument: rapid.SampledFrom([]string{"gauge/G1", "gauge/G2"}).Draw(rt, "instrument"),
					N: rapid.IntRange(1, 3).Draw(rt, "n"), Statistic: "mean"}
			}
			learned := rapid.IntRange(0, op-1).Draw(rt, "learned")
			for _, ns := range []string{nsW, nsV} {
				if ns == nsV && !r.visible {
					continue
				}
				name := fmt.Sprintf("%s-ev-%d", ns, len(rows))
				ev := e.evidence(ns, name, src, tags, bounds[learned])
				r.ev[ns] = ev
				if ns == nsW {
					visibleEv[name] = r.visible
				}
				e.observeM(ns, r.entity, r.pred, v, r.at, ev, r.ref, rowTags, m)
				if c, ok := chr[ns]; ok {
					e.evaluate(ns, c, r.entity, r.ref, ev, r.n, r.at, false)
				}
			}
			if e.feature == a1fMeasurement {
				for _, world := range []string{"w", "v"} {
					if world == "v" && !r.visible {
						continue
					}
					name := fmt.Sprintf("%sq-%s-%d-ev-%d", e.src, world, round, len(rows))
					ev := e.evidence("default", name, src, tags, bounds[learned])
					e.observeM("default", planeEntity(world, r.entity), r.pred, v, r.at, ev,
						fmt.Sprintf("%sq-%s-%d-%d@r1#1", e.src, world, round, len(rows)), rowTags, m)
				}
			}
			rows = append(rows, r)
		case k == 3: // retire
			r := rows[rapid.IntRange(0, len(rows)-1).Draw(rt, "retire")]
			reason := rapid.SampledFrom([]string{domain.RetireSuperseded, domain.RetireSourceDeleted}).Draw(rt, "reason")
			e.retire(nsW, r.ref, reason)
			if r.visible {
				e.retire(nsV, r.ref, reason)
			}
		case k == 4: // reinstate
			r := rows[rapid.IntRange(0, len(rows)-1).Draw(rt, "reinstate")]
			e.reinstate(nsW, r.ref)
			if r.visible {
				e.reinstate(nsV, r.ref)
			}
		default: // re-judge a judged value (conformance), else another value op's slot
			r := rows[rapid.IntRange(0, len(rows)-1).Draw(rt, "rejudge")]
			for ns, c := range chr {
				if ns == nsV && !r.visible || r.pred != "diameter" {
					continue
				}
				e.evaluate(ns, c, r.entity, r.ref, r.ev[ns], r.n, r.at, true)
			}
		}
		bounds = append(bounds, e.boundary())
	}

	var jobs []func() string
	same := func(what, w, v string) string {
		w = strings.ReplaceAll(w, nsW+"-", "")
		v = strings.ReplaceAll(v, nsV+"-", "")
		if w != v {
			return fmt.Sprintf("%s %s: the reader sees something a world without the hidden rows does not give:\nW  %s\nW' %s", e.feature, what, w, v)
		}
		return ""
	}
	// getJob compares one object read of W and W' as the reader, and in W'
	// the reader with the unfenced read.
	getJob := func(what string, read func(scope *domain.TagPredicate, ns string) (domain.ObjectView, error)) func() string {
		return func() string {
			vw, errW := read(aoReader, nsW)
			vv, errV := read(aoReader, nsV)
			if errors.Is(errW, domain.ErrObjectNotFound) != errors.Is(errV, domain.ErrObjectNotFound) {
				return fmt.Sprintf("%s %s: existence differs: W %v, W' %v", e.feature, what, errW, errV)
			}
			if errW != nil && !errors.Is(errW, domain.ErrObjectNotFound) {
				return errW.Error()
			}
			if errV != nil && !errors.Is(errV, domain.ErrObjectNotFound) {
				return errV.Error()
			}
			if errW == nil {
				if msg := same(what, normF(vw), normF(vv)); msg != "" {
					return msg
				}
			}
			vm, errM := read(domain.ScopeMaintenance, nsV)
			if errors.Is(errM, domain.ErrObjectNotFound) != errors.Is(errV, domain.ErrObjectNotFound) {
				return fmt.Sprintf("%s %s: in W' the reader and the unfenced read disagree on existence: %v / %v", e.feature, what, errV, errM)
			}
			if errM == nil {
				if a, b := normF(vv), normF(vm); a != b {
					return fmt.Sprintf("%s %s: in W' the reader's answer differs from the unfenced one:\n%s\n%s", e.feature, what, a, b)
				}
				counts.see(vv)
			}
			return ""
		}
	}
	window := &domain.ObjectTimeWindow{From: base, To: base.Add(301 * time.Minute)}
	samples := []int{len(bounds) - 1, rapid.IntRange(0, len(bounds)-1).Draw(rt, "s1")}
	// The current reads keep ADR-0149's rule, which the as-of reads do not
	// share: they show each property's one maintained winner, and for a
	// caller a hidden winner IS an absent value (no fall-back to a lower
	// candidate the caller could read). So the current read of W as the
	// reader must equal the unfenced read of W with every property whose
	// winning row the reader may not read removed: the fenced read equals
	// the unfenced read filtered by the predicate. In W' the plain
	// differential holds as for the as-of reads.
	currentOf := func(ent string) (reader, filtered []domain.ObjectProperty, found bool, msg string) {
		vr, errR := e.reader.Get(e.ctx, aoReader, nsW, ent)
		vm, errM := e.reader.Get(e.ctx, domain.ScopeMaintenance, nsW, ent)
		for _, err := range []error{errR, errM} {
			if err != nil && !errors.Is(err, domain.ErrObjectNotFound) {
				return nil, nil, false, err.Error()
			}
		}
		for _, p := range vm.Properties {
			if visibleEv[fixtureEvidenceName(p.EvidenceID)] {
				filtered = append(filtered, p)
			}
		}
		return vr.Properties, filtered, errR == nil, ""
	}
	if e.feature != a1fCoverage { // coverage marks only event-window as-of answers
		for _, ent := range a1fEntities {
			jobs = append(jobs, func() string {
				reader, filtered, found, msg := currentOf(ent)
				if msg != "" {
					return msg
				}
				if !found {
					if len(filtered) > 0 {
						return fmt.Sprintf("%s current get %s: not found for the reader, but it may read %s", e.feature, ent, renderCurrent(filtered))
					}
					return ""
				}
				if a, b := renderCurrent(reader), renderCurrent(filtered); a != b {
					return fmt.Sprintf("%s current get %s: the reader's answer is not the unfenced one with hidden winners removed:\nreader   %s\nfiltered %s", e.feature, ent, a, b)
				}
				return ""
			}, func() string {
				// In W' the reader may read every row: its current read is
				// the unfenced one.
				vv, errV := e.reader.Get(e.ctx, aoReader, nsV, ent)
				vm, errM := e.reader.Get(e.ctx, domain.ScopeMaintenance, nsV, ent)
				if errors.Is(errV, domain.ErrObjectNotFound) != errors.Is(errM, domain.ErrObjectNotFound) {
					return fmt.Sprintf("%s current get %s: in W' the reader and the unfenced read disagree on existence: %v / %v", e.feature, ent, errV, errM)
				}
				if errV == nil && errM == nil {
					if a, b := normF(vv), normF(vm); a != b {
						return fmt.Sprintf("%s current get %s: in W' the reader's answer differs from the unfenced one:\n%s\n%s", e.feature, ent, a, b)
					}
					counts.see(vv)
				} else if errV != nil && !errors.Is(errV, domain.ErrObjectNotFound) {
					return errV.Error()
				}
				return ""
			})
		}
	}
	for _, ent := range a1fEntities {
		for _, j := range samples {
			at := bounds[j]
			for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
				var win *domain.ObjectTimeWindow
				if e.feature == a1fCoverage {
					win = window
				}
				jobs = append(jobs, getJob(fmt.Sprintf("%s as-of get %s @%d", view, ent, j), func(scope *domain.TagPredicate, ns string) (domain.ObjectView, error) {
					return e.reader.GetAsOf(e.ctx, scope, ns, ent, domain.ObjectAsOf{At: at, View: view, EventWindow: win})
				}))
			}
		}
	}
	if e.feature == a1fDecimal {
		// Lists over decimals: filters, order, exact sums and the other
		// metrics, current and as of each sample.
		mk := func(asOf *domain.ObjectAsOf) map[string]domain.ObjectsQuery {
			return map[string]domain.ObjectsQuery{
				"filter": {Kind: aoPart, AsOf: asOf, Where: []domain.ObjectCondition{{Property: "amount", Op: domain.ObjectOpGe,
					Values: []domain.StatementValue{{Type: domain.ValueTypeDecimal, Decimal: "3.50"}}}},
					OrderBy: []domain.ObjectOrder{{Property: "amount", Desc: true}}},
				"group": {Kind: aoPart, AsOf: asOf, GroupBy: []string{"grade"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount},
					{Fn: domain.ObjectMetricSum, Property: "amount"}, {Fn: domain.ObjectMetricAvg, Property: "amount"},
					{Fn: domain.ObjectMetricMin, Property: "amount"}, {Fn: domain.ObjectMetricMax, Property: "amount"}}},
				"total": {Kind: aoPart, AsOf: asOf, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "amount"}}},
			}
		}
		lists := map[string]domain.ObjectsQuery{}
		// The current lists, against the same oracle as the current get.
		cur := mk(nil)
		jobs = append(jobs, func() string {
			type obj struct {
				id            string
				amount, grade *domain.StatementValue
			}
			var objs []obj
			for _, ent := range a1fEntities {
				_, filtered, _, msg := currentOf(ent)
				if msg != "" {
					return msg
				}
				if len(filtered) == 0 {
					continue // no value the reader may read: not listed (ADR-0128 D12)
				}
				o := obj{id: ent}
				for i := range filtered {
					switch filtered[i].Property {
					case "amount":
						o.amount = &filtered[i].Value
					case "grade":
						o.grade = &filtered[i].Value
					}
				}
				objs = append(objs, o)
			}
			list := func(q domain.ObjectsQuery) (domain.ObjectsResult, error) {
				q.Namespace = nsW
				return e.reader.List(e.ctx, aoReader, q)
			}
			// filter + order: amount >= 3.50, highest first.
			res, err := list(cur["filter"])
			if err != nil {
				return err.Error()
			}
			var got, want []string
			for _, r := range res.Rows {
				a := "∅"
				for _, v := range r.Values {
					if v.Property == "amount" {
						a = decText(v.Value)
					}
				}
				got = append(got, r.EntityID+"="+a)
			}
			floor := decRat(domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: "3.50"})
			var hits []obj
			for _, o := range objs {
				if o.amount != nil && decRat(*o.amount).Cmp(floor) >= 0 {
					hits = append(hits, o)
				}
			}
			sort.SliceStable(hits, func(i, j int) bool {
				if c := decRat(*hits[i].amount).Cmp(decRat(*hits[j].amount)); c != 0 {
					return c > 0
				}
				return hits[i].id < hits[j].id
			})
			for _, o := range hits {
				want = append(want, o.id+"="+decText(*o.amount))
			}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				return fmt.Sprintf("decimal current list filter: reader %v, unfenced with hidden winners removed %v", got, want)
			}
			// group by grade and the total: count, exact sum, avg, min, max.
			agg := func(os []obj) []string {
				out := []string{new(big.Rat).SetInt64(int64(len(os))).FloatString(6)}
				sum, n := new(big.Rat), 0
				var lo, hi *big.Rat
				for _, o := range os {
					if o.amount == nil {
						continue
					}
					x := decRat(*o.amount)
					sum.Add(sum, x)
					n++
					if lo == nil || x.Cmp(lo) < 0 {
						lo = x
					}
					if hi == nil || x.Cmp(hi) > 0 {
						hi = x
					}
				}
				if n == 0 {
					return append(out, "∅", "∅", "∅", "∅")
				}
				avg := new(big.Rat).Quo(sum, big.NewRat(int64(n), 1))
				return append(out, sum.FloatString(6), avg.FloatString(6), lo.FloatString(6), hi.FloatString(6))
			}
			groups := map[string][]obj{}
			for _, o := range objs {
				k := "∅"
				if o.grade != nil {
					k = o.grade.Text
				}
				groups[k] = append(groups[k], o)
			}
			want = want[:0]
			for k, os := range groups {
				want = append(want, k+" => "+strings.Join(agg(os), ","))
			}
			sort.Strings(want)
			res, err = list(cur["group"])
			if err != nil {
				return err.Error()
			}
			got = got[:0]
			for _, g := range res.Groups {
				k := "∅"
				if len(g.Key) == 1 && g.Key[0].Value.Type != "" {
					k = g.Key[0].Value.Text
				}
				var ms []string
				for _, m := range g.Metrics {
					ms = append(ms, decText(m))
				}
				got = append(got, k+" => "+strings.Join(ms, ","))
			}
			sort.Strings(got)
			if strings.Join(got, "; ") != strings.Join(want, "; ") {
				return fmt.Sprintf("decimal current list group: reader %v, unfenced with hidden winners removed %v", got, want)
			}
			res, err = list(cur["total"])
			if err != nil {
				return err.Error()
			}
			gotTotal := "∅"
			if len(res.Groups) == 1 && len(res.Groups[0].Metrics) == 1 {
				gotTotal = decText(res.Groups[0].Metrics[0])
			}
			if wantTotal := agg(objs)[1]; gotTotal != wantTotal {
				return fmt.Sprintf("decimal current list total: reader %s, unfenced with hidden winners removed %s", gotTotal, wantTotal)
			}
			return ""
		})
		for _, j := range samples {
			for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
				for name, q := range mk(&domain.ObjectAsOf{At: bounds[j], View: view, Entities: a1fEntities}) {
					lists[fmt.Sprintf("%s @%d %s", view, j, name)] = q
				}
			}
		}
		names := make([]string, 0, len(lists))
		for n := range lists {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			q := lists[name]
			jobs = append(jobs, func() string {
				render := func(scope *domain.TagPredicate, ns string) (string, error) {
					qq := q
					qq.Namespace = ns
					res, err := e.reader.List(e.ctx, scope, qq)
					if err != nil {
						return "", err
					}
					return strings.Join(renderRows(res.Rows), "\n") + "|" + strings.Join(renderGroups(res.Groups), "\n"), nil
				}
				w, err := render(aoReader, nsW)
				if err != nil {
					return err.Error()
				}
				v, err := render(aoReader, nsV)
				if err != nil {
					return err.Error()
				}
				if msg := same("list "+name, w, v); msg != "" {
					return msg
				}
				m, err := render(domain.ScopeMaintenance, nsV)
				if err != nil {
					return err.Error()
				}
				if v != m {
					return fmt.Sprintf("decimal list %s: in W' the reader's answer differs from the unfenced one:\n%s\n%s", name, v, m)
				}
				return ""
			})
		}
	}
	if e.feature == a1fMeasurement {
		// The query plane's point and history reads, with and without the
		// instrument filter, over the default-namespace copies.
		for _, ent := range a1fEntities {
			for _, inst := range []string{"", "gauge/G1", "gauge/G2"} {
				for _, kind := range []string{domain.QueryHistory, domain.QueryPoint} {
					jobs = append(jobs, func() string {
						read := func(scope *domain.TagPredicate, world string) (string, error) {
							q := domain.KnowledgeQuery{Kind: kind, EntityID: planeEntity(world, ent), Predicate: "diameter", Instrument: inst}
							if kind == domain.QueryHistory {
								q.From, q.To = base.Add(-time.Hour), base.Add(24*time.Hour)
							}
							res, err := e.plane.Query(e.ctx, q, scope)
							if err != nil {
								return "", err
							}
							var out []string
							for _, row := range res.Rows {
								r := domain.QueryRow{}
								for k, x := range row {
									r[k] = x
								}
								delete(r, "entity_id")
								if id, ok := r["evidence_id"].(string); ok {
									r["evidence_id"] = strings.Replace(fixtureEvidenceName(id), fmt.Sprintf("%sq-%s-", e.src, world), "", 1)
								}
								b, err := json.Marshal(r)
								if err != nil {
									return "", err
								}
								out = append(out, string(b))
							}
							return strings.Join(out, "\n"), nil
						}
						what := fmt.Sprintf("plane %s %s instrument=%q", kind, ent, inst)
						w, err := read(aoReader, "w")
						if err != nil {
							return err.Error()
						}
						v, err := read(aoReader, "v")
						if err != nil {
							return err.Error()
						}
						if w != v {
							return fmt.Sprintf("measurement %s: the reader sees something a world without the hidden rows does not give:\nW  %s\nW' %s", what, w, v)
						}
						m, err := read(domain.ScopeMaintenance, "v")
						if err != nil {
							return err.Error()
						}
						if v != m {
							return fmt.Sprintf("measurement %s: in W' the reader's answer differs from the unfenced one:\n%s\n%s", what, v, m)
						}
						if strings.Contains(v, `"measurement"`) {
							counts.measured.Add(1)
						}
						return ""
					})
				}
			}
		}
	}
	if msg := parallel(jobs); msg != "" {
		rt.Fatal(msg)
	}
}

// observeM is observe with a measurement context.
func (e *aoEnv) observeM(ns, entity, pred string, v domain.StatementValue, at time.Time, ev domain.EvidenceID, ref string, rowTags []string, m *domain.MeasurementContext) {
	e.t.Helper()
	v.Predicate = pred
	if _, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: pred,
		Value: v, OccurredAt: at, EvidenceID: ev, SourceRef: ref, Classification: rowTags, Measurement: m}); err != nil {
		e.t.Fatal(err)
	}
}

// runA1Feature runs the feature's differential over random histories and
// fails when the feature never reached a compared answer.
func runA1Feature(t *testing.T, feature string) {
	e := newA1FEnv(t, feature)
	if feature == a1fCoverage {
		// Both sources overwrite their history; the erp side connected in
		// the middle of the event range, so earlier erp values are the last
		// values it still had at connection (ADR-0161 D6, D7).
		connected := time.Date(2026, 6, 1, 2, 30, 0, 0, time.UTC)
		var rows []domain.SourceCoverage
		for _, p := range []string{"diameter", "amount", "grade"} {
			rows = append(rows,
				domain.SourceCoverage{SourceID: e.src + "-erp", Kind: aoPart, Property: p, Coverage: domain.CoverageOverwritten,
					ConnectedAt: connected, DraftedBy: "test"},
				domain.SourceCoverage{SourceID: e.src + "-crm", Kind: aoPart, Property: p, Coverage: domain.CoverageKept,
					ConnectedAt: connected, DraftedBy: "test"})
		}
		if err := e.cov.DraftCoverage(e.ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	var counts a1fCounts
	round := 0
	checkRounds(t, func(rt *rapid.T) {
		round++
		runA1F(rt, e, round, &counts)
	})
	var seen int64
	switch feature {
	case a1fMeasurement:
		seen = counts.measured.Load()
	case a1fConformance:
		seen = counts.judged.Load()
	case a1fCoverage:
		seen = counts.preconn.Load()
	case a1fDecimal:
		seen = counts.decimals.Load()
	}
	if seen == 0 {
		t.Fatalf("ADR-0161 A1 %s: the reader never saw the feature in W': the differential compared nothing", feature)
	}
}

// renderCurrent renders a current read's properties for the filtered
// comparison: value, provenance and the feature fields of each. The conflict
// flag and alternatives are per caller by ADR-0149 (re-checked against what
// the caller may read), so they are not part of the filtered oracle.
func renderCurrent(ps []domain.ObjectProperty) string {
	var sb strings.Builder
	for _, line := range strings.Split(normF(domain.ObjectView{Properties: ps}), "\n") {
		if strings.HasPrefix(line, "P ") {
			if i := strings.Index(line, " conflict="); i > 0 {
				line = line[:i]
			}
		}
		if line == "" || strings.HasPrefix(line, "  alt ") || strings.HasPrefix(line, " kind=") {
			continue
		}
		sb.WriteString(line + "\n")
	}
	return sb.String()
}

// decRat is a number or decimal value as an exact rational (zero for any
// other value, which callers never compare).
func decRat(v domain.StatementValue) *big.Rat {
	switch v.Type {
	case domain.ValueTypeDecimal:
		if r, ok := domain.DecimalRat(v.Decimal); ok {
			return r
		}
	case "number":
		return new(big.Rat).SetFloat64(v.Number)
	}
	return new(big.Rat)
}

// decText renders a metric or value by its exact value (6 places), so a
// sum's scale ("3.50" or "3.5") never decides a comparison.
func decText(v domain.StatementValue) string {
	if v.Type == "" {
		return "∅"
	}
	return decRat(v).FloatString(6)
}
