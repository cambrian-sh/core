package objects

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// Series reads and window summaries (ADR-0161 D6, owned here; ADR-0163 rule
// inputs and ADR-0165 datasets call them). A series property (D1) has no
// single current value: it is read as a window of its values —
//
//	last X duration  event time in (T − X, T], admitted by the view at T
//	last N values    the N latest by event time, admitted by the view at T
//
// — every point fenced like any typed row (evidence + row classification), and
// summarised by Summarize, the ONE summary implementation (GetObject's series
// section, ReadSeries and the batched read all call it).

// checkWindow validates a series window.
func checkWindow(w domain.ObjectSeriesWindow, what string) error {
	switch {
	case w.LastDuration > 0 && w.LastN > 0:
		return invalid("%s: a window is last_duration or last_n, not both", what)
	case w.LastDuration > 0:
		return nil
	case w.LastN > 0 && w.LastN <= domain.ObjectsSeriesMaxN:
		return nil
	case w.LastN > domain.ObjectsSeriesMaxN:
		return invalid("%s: last_n %d, at most %d", what, w.LastN, domain.ObjectsSeriesMaxN)
	}
	return invalid("%s: a window needs last_duration > 0 or last_n > 0", what)
}

// seriesPoint is one point with its row id (the summary's tie-break).
type seriesPoint struct {
	domain.ObjectSeriesPoint
	ID int64
}

// readSeriesPoints reads, for every pair, prop's points in window under view
// at the pair's T, oldest first by (event time, id). A duration window holding
// more than ObjectsSeriesMaxPoints points is refused (never truncated).
func readSeriesPoints(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair,
	view, prop, typ string, w domain.ObjectSeriesWindow) ([][]seriesPoint, error) {
	out := make([][]seriesPoint, len(pairs))
	for start := 0; start < len(pairs); start += historyChunk {
		end := min(start+historyChunk, len(pairs))
		b := &sqlb{scope: scope}
		limit := w.LastN
		if w.LastDuration > 0 {
			limit = domain.ObjectsSeriesMaxPoints + 1
		}
		sql := b.pairsCTE(pairs[start:end]) + `
			SELECT p.ord, s.id, s.predicate, s.value_type, s.value_date, s.value_number, s.value_text, s.value_entity_id, s.value_decimal,
				s.occurred_at, s.src, s.ev, s.learned_at
			FROM p CROSS JOIN LATERAL (
				SELECT o.id, o.predicate, o.value_type, o.value_date, o.value_number, o.value_text, o.value_entity_id, o.value_decimal::text AS value_decimal,
					o.occurred_at, COALESCE(e.source_id, '') AS src, COALESCE('ev_' || o.evidence_id::text, '') AS ev, o.learned_at
				FROM observations o LEFT JOIN evidence e ON e.id = o.evidence_id
				WHERE o.namespace_id = ` + b.arg(ns) + ` AND o.entity_id = p.entity AND o.predicate = ` + b.arg(prop) +
			` AND o.value_type = ` + b.arg(typ) + viewPredicate("o", "p.t", view)
		if w.LastDuration > 0 {
			sql += ` AND o.occurred_at > p.t - ` + b.arg(w.LastDuration.Microseconds()) + `::bigint * interval '1 microsecond' AND o.occurred_at <= p.t`
		}
		sql += b.typedRowVisible("o.evidence_id", "o.classification") + `
				ORDER BY o.occurred_at DESC, o.id DESC LIMIT ` + fmt.Sprint(limit) + `) s
			ORDER BY p.ord, s.occurred_at, s.id`
		rows, err := tx.Query(ctx, sql, b.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c Candidate
			var ord, id int64
			var learned *time.Time
			if err := scanValue(rows, &c, func(v ...any) []any {
				return append(append([]any{&ord, &id}, v...), &c.At, &c.Source, &c.EvidenceID, &learned)
			}); err != nil {
				rows.Close()
				return nil, err
			}
			p := seriesPoint{ID: id, ObjectSeriesPoint: domain.ObjectSeriesPoint{Value: c.Value, At: c.At, Source: c.Source, EvidenceID: c.EvidenceID}}
			if learned != nil {
				l := learned.UTC()
				p.LearnedAt = &l
			}
			i := start + int(ord) - 1
			out[i] = append(out[i], p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, ps := range out {
		if w.LastDuration > 0 && len(ps) > domain.ObjectsSeriesMaxPoints {
			return nil, fmt.Errorf("%w: the window of %s holds more than %d points; read a shorter window or last_n",
				domain.ErrCannotExpress, prop, domain.ObjectsSeriesMaxPoints)
		}
	}
	return out, nil
}

// Summarize computes a window's summary over points ordered by (event time,
// id) — the one summary implementation (ADR-0161 D6). additive: the property
// may be summed (ADR-0161 D9).
func Summarize(points []domain.ObjectSeriesPoint, w domain.ObjectSeriesWindow, additive bool) domain.ObjectWindowSummary {
	s := domain.ObjectWindowSummary{Points: len(points)}
	if len(points) == 0 {
		return s
	}
	first, last := points[0].At, points[len(points)-1].At
	lv := points[len(points)-1].Value
	s.First, s.Last, s.LastValue = &first, &last, &lv
	switch {
	case w.LastN > 0:
		s.Coverage = math.Min(1, float64(len(points))/float64(w.LastN))
	case w.LastDuration > 0:
		s.Coverage = math.Max(0, math.Min(1, float64(last.Sub(first))/float64(w.LastDuration)))
	}
	if points[0].Value.Type != "number" {
		return s
	}
	var sum float64
	mn, mx := points[0].Value.Number, points[0].Value.Number
	for _, p := range points {
		x := p.Value.Number
		sum += x
		mn, mx = math.Min(mn, x), math.Max(mx, x)
	}
	avg := sum / float64(len(points))
	s.Avg, s.Min, s.Max = &avg, &mn, &mx
	if additive {
		s.Sum = &sum
	}
	// Least squares over event time in hours since the first point.
	var sx, sy float64
	n := float64(len(points))
	for _, p := range points {
		sx += p.At.Sub(first).Hours()
		sy += p.Value.Number
	}
	mxh, myv := sx/n, sy/n
	var sxx, sxy float64
	for _, p := range points {
		dx := p.At.Sub(first).Hours() - mxh
		sxx += dx * dx
		sxy += dx * (p.Value.Number - myv)
	}
	if sxx > 0 {
		slope := sxy / sxx
		s.Slope = &slope
	}
	return s
}

// seriesOf renders points as a series window with its summary.
func seriesOf(prop string, w domain.ObjectSeriesWindow, ps []seriesPoint, additive, omitPoints bool) domain.ObjectSeries {
	pts := make([]domain.ObjectSeriesPoint, len(ps))
	for i, p := range ps {
		pts[i] = p.ObjectSeriesPoint
	}
	out := domain.ObjectSeries{Property: prop, Window: w, Summary: Summarize(pts, w, additive)}
	if !omitPoints {
		out.Points = pts
	}
	return out
}

func additiveProp(vs domain.ValueSpec) bool {
	return vs.EffectiveAggregation().Class == domain.AggregationAdditive
}

// readSeriesSection reads GetObject's series section: every declared series
// property's latest ObjectsSeriesDefaultN points under view at t (view "" =
// the current read, t = now), with their summary.
func readSeriesSection(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, spec domain.KindSpec, ns, entityID, view string, t time.Time) ([]domain.ObjectSeries, error) {
	var out []domain.ObjectSeries
	w := domain.ObjectSeriesWindow{LastN: domain.ObjectsSeriesDefaultN}
	for _, p := range seriesPreds(spec) {
		vs := spec.Predicates[p]
		pts, err := readSeriesPoints(ctx, tx, scope, ns, []histPair{{Entity: entityID, At: t}}, view, p, vs.Type, w)
		if err != nil {
			return nil, fmt.Errorf("objects: series %s: %w", p, err)
		}
		if len(pts[0]) == 0 {
			continue
		}
		out = append(out, seriesOf(p, w, pts[0], additiveProp(vs), false))
	}
	return out, nil
}

// Series answers ReadSeries: one series property's window of one object as
// of req.AsOf (nil = now) and its summary. The object must exist for the
// reader at T exactly as for GetObject.
func (r *Reader) Series(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectSeriesRequest) (_ domain.ObjectSeriesResult, err error) {
	seriesView := viewCurrent
	if req.AsOf != nil {
		seriesView = asOfView(req.AsOf.View, req.AsOf.Unrecorded)
	}
	ctx, obs := r.startRead(ctx, shapeSeries, seriesView)
	defer func() { obs.done(ctx, err) }()
	if scope == nil {
		return domain.ObjectSeriesResult{}, domain.ErrQueryScopeMissing
	}
	if err := checkWindow(req.Window, "window"); err != nil {
		return domain.ObjectSeriesResult{}, err
	}
	ns := orDefault(req.Namespace)
	reg, rels := r.kinds.KindsFor(ns), r.relations.RelationsFor(ns)
	if req.AsOf != nil && !req.AsOf.At.IsZero() {
		reg, rels = r.declarationsAt(ns, req.AsOf.At.UTC(), req.AsOf.View) // ADR-0161 D6 revision 8
	}
	spec, ok := reg.ObjectKind(req.EntityID)
	if !ok || !spec.Table {
		return domain.ObjectSeriesResult{}, domain.ErrObjectNotFound
	}
	obs.resolved(ns, spec.Kind)
	vs, ok := spec.Predicates[req.Property]
	if !ok {
		return domain.ObjectSeriesResult{}, invalid("property %q is not declared on kind %q", req.Property, spec.Kind)
	}
	switch vs.EffectiveTemporal() {
	case domain.TemporalSeries, domain.TemporalBalance:
	default:
		return domain.ObjectSeriesResult{}, invalid("property %q of kind %q is neither a series nor a balance (it has a current value: read it with GetObject)", req.Property, spec.Kind)
	}
	if err := checkSeriesFns(spec, vs, req.Property, req.Fns); err != nil {
		return domain.ObjectSeriesResult{}, err
	}
	view, at := viewCurrent, r.now()
	var a asOfSpec
	if req.AsOf != nil {
		var err error
		if a, err = checkAsOf(*req.AsOf); err != nil {
			return domain.ObjectSeriesResult{}, err
		}
		view, at = a.View, a.At
	}
	out := domain.ObjectSeriesResult{EntityID: req.EntityID}
	err = r.read(ctx, func(tx pgx.Tx) error {
		// The window first: a point of a series property in it is an admitted,
		// readable value of the object at T, which existsAt counts without
		// reading the object's every point again (ENG-2703).
		pts, err := readSeriesPoints(ctx, tx, scope, ns, []histPair{{Entity: req.EntityID, At: at}}, view, req.Property, vs.Type, req.Window)
		if err != nil {
			return err
		}
		hasPoint := vs.EffectiveTemporal() == domain.TemporalSeries && len(pts[0]) > 0
		exists, err := r.existsAt(ctx, tx, scope, reg, rels, ns, spec, req.EntityID, view, at, hasPoint)
		if err != nil {
			return err
		}
		if !exists {
			return domain.ErrObjectNotFound
		}
		out.Series = seriesOf(req.Property, req.Window, pts[0], additiveProp(vs), req.OmitPoints)
		return nil
	})
	if err != nil {
		if errorsIsNotFound(err) {
			return domain.ObjectSeriesResult{}, domain.ErrObjectNotFound
		}
		return domain.ObjectSeriesResult{}, err
	}
	if req.AsOf != nil {
		out.AsOf = a.answer(domain.ObjectBoundPoint)
	}
	return out, nil
}

// existsAt applies the existence rule at T in view (the current view: as of
// now over the current rows) — the series of an object the reader may not know
// exists is not found, like the object. hasPoint: the caller read an
// admitted, readable point of one of spec's series properties at T.
func (r *Reader) existsAt(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	rels *domain.RelationRegistry, ns string, spec domain.KindSpec, entityID, view string, at time.Time, hasPoint bool) (bool, error) {
	// The mint and the caller's point decide it without the candidates when
	// assemble's rule holds on them alone (ENG-2703): minted (no handle, a
	// handle minted by T, the current view, or — the known view — a counted
	// value such as the point) and visible (a readable mint or the point,
	// which is a series value). Only otherwise are the candidates read: for
	// a series object that is every one of its points.
	mint := make([]histRaw, 1)
	if err := readMints(ctx, tx, scope, ns, []histPair{{Entity: entityID, At: at}}, mint); err != nil {
		return false, err
	}
	m := mint[0]
	minted := !m.HasHandle || m.Minted || view == viewCurrent || (hasPoint && isKnownView(view))
	if minted && ((m.HasHandle && m.MintVisible) || hasPoint) {
		return true, nil
	}
	raws, err := readHistory(ctx, tx, scope, reg, ns, []histPair{{Entity: entityID, At: at}},
		histOpts{View: view, Links: true, LinkMode: r.linkMode})
	if err != nil {
		return false, err
	}
	raw := raws[0]
	if view == viewCurrent {
		raw.Minted = true // the current read: a handle exists now
	}
	st := assemble(spec, reg, rels, ns, entityID, raw, asOfSpec{At: at, View: view}, nil)
	return st.Exists, nil
}

// seriesFns are the window summaries a caller may name.
var seriesFns = set("avg", "min", "max", "count", "sum", "slope", "last")

// checkSeriesFns refuses an unknown summary, and a sum over time the property
// does not admit (ADR-0161 D9): a balance (a level: its values over time do
// not add up — avg, min, max, last do) or a series that is not additive.
func checkSeriesFns(spec domain.KindSpec, vs domain.ValueSpec, name string, fns []string) error {
	for _, fn := range fns {
		if !seriesFns[fn] {
			return invalid("fns: unknown summary %q (avg, min, max, count, sum, slope, last)", fn)
		}
		if fn != "sum" {
			continue
		}
		switch {
		case vs.EffectiveTemporal() == domain.TemporalBalance:
			return fmt.Errorf("%w: sum of %q (kind %q): a balance summed over time — a level does not add up across time; use avg, min, max or last",
				domain.ErrCannotExpress, name, spec.Kind)
		case !additiveProp(vs):
			return fmt.Errorf("%w: sum of %q (kind %q): the series is not declared additive", domain.ErrCannotExpress, name, spec.Kind)
		}
	}
	return nil
}
