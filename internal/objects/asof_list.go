package objects

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/sqlfence"
)

// The as-of list (ADR-0161 D6): a bounded set of objects answered as of T.
// The bound resolves to a candidate entity set through history (the entity
// set as given; the objects reached by a link filter's links as of T; the
// objects with a value whose event time falls in the window), each object's
// state is computed by readHistory + assemble — the point read's code over many
// pairs — and the request's conditions, order, page and groups are applied to
// those states. Comparison follows the list's rules: an absent value matches
// no condition but is_null, sorts last in either direction and groups under the
// empty key; the entity id is the final ascending sort key; text compares by
// code point.

func (r *Reader) listAsOf(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectsQuery, c checked,
	reg *domain.KindRegistry, rels *domain.RelationRegistry) (domain.ObjectsResult, error) {
	if c.Paged {
		return r.listAsOfPaged(ctx, scope, q, c, reg, rels)
	}
	out := domain.ObjectsResult{Kind: c.Spec.Kind, DeclVersion: c.DeclVersion, AsOf: c.AsOf.answer(c.Bound)}
	var cur *cursor
	if !c.Group {
		var err error
		if cur, err = decodeToken(q, c); err != nil {
			return domain.ObjectsResult{}, err
		}
	}
	ns := c.Namespace
	a := *c.AsOf
	err := r.read(ctx, func(tx pgx.Tx) error {
		set, err := r.resolveBound(ctx, tx, scope, reg, rels, c)
		if err != nil {
			return err
		}
		views, err := r.admittedViews(ctx, tx, scope, reg, rels, c, set)
		if err != nil {
			return err
		}
		if c.Group {
			out.Groups, out.Truncated, err = groupViews(totalsOf(c), views)
			return err
		}
		sortViews(c, views)
		start := 0
		if cur != nil {
			start = len(views)
			for i, v := range views {
				if compareRowKeys(c, viewKeys(c, v), v.EntityID, cur.Keys, cur.ID) > 0 {
					start = i
					break
				}
			}
		}
		for i := start; i < len(views); i++ {
			v := views[i]
			if len(out.Rows) == c.PageSize {
				last := views[i-1]
				out.NextPageToken = encodeToken(q, c, viewKeys(c, last), last.EntityID)
				break
			}
			out.Rows = append(out.Rows, rowOf(c, v))
		}
		return withErasedInputs(ctx, tx, scope, ns, a, out.Rows)
	})
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	return out, nil
}

// admittedViews computes the as-of states of set and keeps the objects of the
// list's kind that exist and satisfy its conditions, in set's order (a stale
// value is absent unless IncludeStale, ADR-0161 D9).
func (r *Reader) admittedViews(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	rels *domain.RelationRegistry, c checked, set []string) ([]domain.ObjectView, error) {
	states, err := r.statesAt(ctx, tx, scope, reg, rels, c.Namespace, set, *c.AsOf, listProps(c))
	if err != nil {
		return nil, err
	}
	var views []domain.ObjectView
	for _, id := range set {
		st, ok := states[id]
		if !ok || !st.Exists || st.View.Kind != c.Spec.Kind {
			continue
		}
		v := st.View
		if len(c.Fresh) > 0 {
			kept := v.Properties[:0:0]
			for _, p := range v.Properties {
				if _, fresh := c.Fresh[p.Property]; !(fresh && p.Stale) {
					kept = append(kept, p)
				}
			}
			v.Properties = kept
		}
		if !condsHold(v, c.Where) {
			continue
		}
		views = append(views, v)
	}
	return views, nil
}

// totalsOf is c as its groups are computed: with GroupTotals, one bucket over
// every object (the groups added up).
func totalsOf(c checked) checked {
	if c.Totals {
		c.GroupBy = nil
	}
	return c
}

// rowOf renders one listed object's requested fields.
func rowOf(c checked, v domain.ObjectView) domain.ObjectRow {
	row := domain.ObjectRow{EntityID: v.EntityID}
	for _, f := range c.Fields {
		if val, ok := propValue(v, f.Name); ok {
			ov := domain.ObjectValue{Property: f.Name, Value: val, Unit: unitOr("", c.Spec, f.Name)}
			if p, ok := propOf(v, f.Name); ok { // the known view's clocks (D6 revision 7)
				ov.SourceRecordedAt, ov.KnownAt, ov.KnownBasis = p.SourceRecordedAt, p.KnownAt, p.KnownBasis
			}
			row.Values = append(row.Values, ov)
		}
	}
	return row
}

// withErasedInputs sets each listed row's erased inputs, as GetObjectAsOf
// reports them (ADR-0161 D12, ENG-2438).
func withErasedInputs(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, a asOfSpec, rows []domain.ObjectRow) error {
	if len(rows) == 0 {
		return nil
	}
	pairs := make([]histPair, len(rows))
	for i, row := range rows {
		pairs[i] = histPair{Entity: row.EntityID, At: a.At}
	}
	erased, err := readErasedInputsPairs(ctx, tx, scope, ns, pairs, a.View)
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].ErasedInputs = erased[i]
	}
	return nil
}

// listAsOfPaged answers a paged as-of list (ObjectAsOf.Paged, ADR-0161 D6
// amendment, ENG-2877): the event window's candidates are read in entity-id
// order after the token's position. A group request reads up to
// ObjectsAsOfMaxResolved of them and answers their groups (or totals); a list
// reads them in chunks of a page until the page is full or that many were
// examined. The token names the last candidate read (or the last row
// returned), so the next request starts after it; no token means the window
// is exhausted. Entity-set and link-filter bounds still apply to every page,
// each resolved within its own bound as on an unpaged list.
func (r *Reader) listAsOfPaged(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectsQuery, c checked,
	reg *domain.KindRegistry, rels *domain.RelationRegistry) (domain.ObjectsResult, error) {
	out := domain.ObjectsResult{Kind: c.Spec.Kind, DeclVersion: c.DeclVersion, AsOf: c.AsOf.answer(c.Bound)}
	cur, err := decodeToken(q, c)
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	after := ""
	if cur != nil {
		after = cur.ID
	}
	a := *c.AsOf
	err = r.read(ctx, func(tx pgx.Tx) error {
		var keep map[string]bool // the other bounds, resolved once
		meet := func(ids []string) {
			next := map[string]bool{}
			for _, id := range ids {
				if keep == nil || keep[id] {
					next[id] = true
				}
			}
			keep = next
		}
		if len(c.Entities) > 0 {
			meet(c.Entities)
		}
		for i, lf := range c.Links {
			ids, err := r.linkSources(ctx, tx, scope, reg, rels, c, a, lf)
			if err != nil {
				return fmt.Errorf("links[%d]: %w", i, err)
			}
			meet(ids)
		}
		chunk := domain.ObjectsAsOfMaxResolved
		if !c.Group {
			chunk = c.PageSize
		}
		var views []domain.ObjectView
		for examined := 0; ; {
			ids, last, scanned, err := windowEntitiesAfter(ctx, tx, scope, c, a, after, chunk)
			if err != nil {
				return err
			}
			examined += scanned
			full := scanned == chunk
			if scanned > 0 {
				after = last
			}
			set := ids
			if keep != nil {
				set = make([]string, 0, len(ids))
				for _, id := range ids {
					if keep[id] {
						set = append(set, id)
					}
				}
			}
			vs, err := r.admittedViews(ctx, tx, scope, reg, rels, c, set)
			if err != nil {
				return err
			}
			if c.Group {
				out.Groups, out.Truncated, err = groupViews(totalsOf(c), vs)
				if err != nil {
					return err
				}
				if full {
					out.NextPageToken = encodeToken(q, c, nil, after)
				}
				return nil
			}
			for i, v := range vs {
				if len(views) == c.PageSize {
					// The page filled inside this chunk: continue after the
					// last row returned.
					out.NextPageToken = encodeToken(q, c, nil, vs[i-1].EntityID)
					break
				}
				views = append(views, v)
			}
			if out.NextPageToken != "" || !full {
				break
			}
			if len(views) == c.PageSize || examined >= domain.ObjectsAsOfMaxResolved {
				out.NextPageToken = encodeToken(q, c, nil, after)
				break
			}
		}
		for _, v := range views {
			out.Rows = append(out.Rows, rowOf(c, v))
		}
		return withErasedInputs(ctx, tx, scope, c.Namespace, a, out.Rows)
	})
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	return out, nil
}

// statesAt computes the as-of states of ids at a.At (nil map entries for ids
// that are not table objects). props, when not nil, are the only properties
// the caller reads from the states: only their candidates are read
// (histOpts.Props, ENG-2703). A state is then exact for those properties, and
// an object the narrowed read finds existing exists (its values, links or
// mint are a subset of the full read's). An object it finds absent may exist
// through a property not read, so those are read again in full.
func (r *Reader) statesAt(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	rels *domain.RelationRegistry, ns string, ids []string, a asOfSpec, props []string) (map[string]asOfState, error) {
	type item struct {
		id   string
		spec domain.KindSpec
	}
	byKind := map[string][]item{}
	var kinds []string
	for _, id := range ids {
		spec, ok := reg.ObjectKind(id)
		if !ok || !spec.Table {
			continue
		}
		if _, seen := byKind[spec.Kind]; !seen {
			kinds = append(kinds, spec.Kind)
		}
		byKind[spec.Kind] = append(byKind[spec.Kind], item{id, spec})
	}
	sort.Strings(kinds)
	out := map[string]asOfState{}
	for _, k := range kinds {
		items := byKind[k]
		spec := items[0].spec
		var overwritten map[string]time.Time
		if a.Window != nil {
			var err error
			if overwritten, err = overwrittenSince(ctx, tx, spec.Kind); err != nil {
				return nil, err
			}
		}
		read := func(items []item, props []string) error {
			pairs := make([]histPair, len(items))
			for i, it := range items {
				pairs[i] = histPair{Entity: it.id, At: a.At}
			}
			raws, err := readHistory(ctx, tx, scope, reg, ns, pairs, histOpts{View: a.View, Window: a.Window, Links: true, LinkMode: r.linkMode,
				Conf: hasFreshness(spec), Props: props})
			if err != nil {
				return err
			}
			for i, it := range items {
				out[it.id] = assemble(spec, reg, rels, ns, it.id, raws[i], a, overwritten)
			}
			return nil
		}
		narrow := narrowProps(spec, props)
		if err := read(items, narrow); err != nil {
			return nil, err
		}
		if narrow == nil {
			continue
		}
		var absent []item
		for _, it := range items {
			if !out[it.id].Exists {
				absent = append(absent, it)
			}
		}
		if len(absent) > 0 {
			if err := read(absent, nil); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// narrowProps is props as a candidate filter for spec: nil (read every
// predicate) when props is nil or names every declared property.
func narrowProps(spec domain.KindSpec, props []string) []string {
	if props == nil {
		return nil
	}
	want := map[string]bool{}
	for _, p := range props {
		want[p] = true
	}
	for p := range spec.Predicates {
		if !want[p] {
			out := make([]string, 0, len(want))
			for p := range want {
				out = append(out, p)
			}
			sort.Strings(out)
			return out
		}
	}
	return nil
}

// listProps are the properties an as-of list reads from each state: its
// fields, conditions, sort keys, group keys and metrics.
func listProps(c checked) []string {
	var out []string
	for _, p := range c.Fields {
		out = append(out, p.Name)
	}
	for _, w := range c.Where {
		out = append(out, w.Prop.Name)
	}
	for _, k := range c.OrderBy {
		out = append(out, k.Prop.Name)
	}
	for _, g := range c.GroupBy {
		out = append(out, g.Name)
	}
	for _, m := range c.Metrics {
		if m.Prop != nil {
			out = append(out, m.Prop.Name)
		}
	}
	if out == nil {
		return []string{} // a count of objects alone reads no property
	}
	return out
}

// resolveBound resolves the list's bounds to its candidate entity set (the
// intersection of every bound given, sorted), refusing one that resolves to
// more than domain.ObjectsAsOfMaxResolved objects.
func (r *Reader) resolveBound(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	rels *domain.RelationRegistry, c checked) ([]string, error) {
	var set map[string]bool
	meet := func(ids []string) {
		next := map[string]bool{}
		for _, id := range ids {
			if set == nil || set[id] {
				next[id] = true
			}
		}
		set = next
	}
	if len(c.Entities) > 0 {
		meet(c.Entities)
	}
	a := *c.AsOf
	if a.Window != nil {
		ids, err := windowEntities(ctx, tx, scope, c, a)
		if err != nil {
			return nil, err
		}
		meet(ids)
	}
	for i, lf := range c.Links {
		ids, err := r.linkSources(ctx, tx, scope, reg, rels, c, a, lf)
		if err != nil {
			return nil, fmt.Errorf("links[%d]: %w", i, err)
		}
		meet(ids)
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func tooBroad(what string) error {
	return fmt.Errorf("%w: the %s resolves to more than %d objects as of this time; narrow it (a smaller "+
		"window, a more selective link filter, or an entity set)", domain.ErrCannotExpress, what, domain.ObjectsAsOfMaxResolved)
}

// windowEntities: the objects of the kind with an observation (admitted by the
// view at T and readable) or a standing item value whose event time falls in
// the window. idx_observations_ns_time serves it.
func windowEntities(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, c checked, a asOfSpec) ([]string, error) {
	b := &sqlb{scope: scope}
	t := b.arg(a.At) + "::timestamptz"
	prefix := c.Spec.ObjectPrefix()
	nsArg, from, to := b.arg(c.Namespace), b.arg(a.Window.From), b.arg(a.Window.To)
	pre := b.arg(prefix + "/")
	// The entities first (the index range of the window), then per entity one
	// LATERAL … LIMIT 1 that stops at its first admitted, readable row: the
	// view and the fence run per entity, not per row of the window (an EXISTS
	// is decorrelated by the planner into a semi-join over every row).
	sql := `SELECT w.entity_id FROM (SELECT DISTINCT entity_id FROM observations
			WHERE namespace_id = ` + nsArg + ` AND occurred_at >= ` + from + ` AND occurred_at < ` + to + ` AND starts_with(entity_id, ` + pre + `)) w
		CROSS JOIN LATERAL (SELECT 1 FROM observations o WHERE o.namespace_id = ` + nsArg + ` AND o.entity_id = w.entity_id
			AND o.occurred_at >= ` + from + ` AND o.occurred_at < ` + to + viewPredicate("o", t, a.View) + b.typedRowVisible("o.evidence_id", "o.classification") + ` LIMIT 1) admitted
		UNION
		SELECT DISTINCT r.entity_id FROM resolutions r JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
		WHERE r.namespace_id = ` + nsArg + ` AND starts_with(r.entity_id, ` + pre + `) AND ` + ResolutionAsOf("r", t) +
		` AND ki.asserted_at >= ` + from + ` AND ki.asserted_at < ` + to
	fence, fargs := textArrayFence(scope, "ki.classification", len(b.args))
	b.args = append(b.args, fargs...)
	sql += fence + ` LIMIT ` + fmt.Sprint(domain.ObjectsAsOfMaxResolved+1)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if len(ids) > domain.ObjectsAsOfMaxResolved {
		return nil, tooBroad("event window")
	}
	return ids, nil
}

// windowEntitiesAfter is windowEntities for a paged list (ENG-2877): the
// window's next candidates in entity-id order after `after` ("" = from the
// first), never refused. It scans at most limit entities (the ones with a row
// in the window, or a standing item value asserted in it) and returns those
// admitted as windowEntities admits them, plus the last id scanned — the next
// page's position, even when none of the scanned ids is admitted. The scan
// walks the entity index (idx_observations_entity_time) from `after` and
// stops after limit ids, so a page costs its own entities, not the window's.
// The order is the database's (the column's collation); callers never
// re-sort.
func windowEntitiesAfter(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, c checked, a asOfSpec, after string, limit int) (ids []string, last string, scanned int, err error) {
	b := &sqlb{scope: scope}
	t := b.arg(a.At) + "::timestamptz"
	prefix := c.Spec.ObjectPrefix()
	nsArg, from, to := b.arg(c.Namespace), b.arg(a.Window.From), b.arg(a.Window.To)
	pre, aft := b.arg(prefix+"/"), b.arg(after)
	lim := fmt.Sprint(limit)
	// Scanned: (id, admitted already). An observation-backed id is admitted
	// below; an item value's id passed its fence here.
	sql := `SELECT u.entity_id, bool_or(u.item) FROM (
		(SELECT DISTINCT entity_id, false AS item FROM observations
			WHERE namespace_id = ` + nsArg + ` AND entity_id > ` + aft + ` AND starts_with(entity_id, ` + pre + `)
			AND occurred_at >= ` + from + ` AND occurred_at < ` + to + ` ORDER BY entity_id LIMIT ` + lim + `)
		UNION ALL
		(SELECT DISTINCT r.entity_id, true FROM resolutions r JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
			WHERE r.namespace_id = ` + nsArg + ` AND r.entity_id > ` + aft + ` AND starts_with(r.entity_id, ` + pre + `) AND ` + ResolutionAsOf("r", t) +
		` AND ki.asserted_at >= ` + from + ` AND ki.asserted_at < ` + to
	fence, fargs := textArrayFence(scope, "ki.classification", len(b.args))
	b.args = append(b.args, fargs...)
	sql += fence + ` ORDER BY r.entity_id LIMIT ` + lim + `)) u GROUP BY u.entity_id ORDER BY u.entity_id LIMIT ` + lim
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, "", 0, err
	}
	type scanRow struct {
		id   string
		item bool
	}
	var all []scanRow
	for rows.Next() {
		var s scanRow
		if err := rows.Scan(&s.id, &s.item); err != nil {
			rows.Close()
			return nil, "", 0, err
		}
		all = append(all, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", 0, err
	}
	if len(all) == 0 {
		return nil, "", 0, nil
	}
	var check []string
	for _, s := range all {
		if !s.item {
			check = append(check, s.id)
		}
	}
	admitted := map[string]bool{}
	if len(check) > 0 {
		// windowEntities' admission, per scanned entity: a row in the window
		// the view admits at T and the reader may see.
		ab := &sqlb{scope: scope}
		at := ab.arg(a.At) + "::timestamptz"
		ans, af, atTo := ab.arg(c.Namespace), ab.arg(a.Window.From), ab.arg(a.Window.To)
		q := `SELECT s.id FROM unnest(` + ab.arg(check) + `::text[]) AS s(id)
			CROSS JOIN LATERAL (SELECT 1 FROM observations o WHERE o.namespace_id = ` + ans + ` AND o.entity_id = s.id
			AND o.occurred_at >= ` + af + ` AND o.occurred_at < ` + atTo + viewPredicate("o", at, a.View) +
			ab.typedRowVisible("o.evidence_id", "o.classification") + ` LIMIT 1) admitted`
		arows, err := tx.Query(ctx, q, ab.args...)
		if err != nil {
			return nil, "", 0, err
		}
		got, err := pgx.CollectRows(arows, pgx.RowTo[string])
		if err != nil {
			return nil, "", 0, err
		}
		for _, id := range got {
			admitted[id] = true
		}
	}
	for _, s := range all {
		if s.item || admitted[s.id] {
			ids = append(ids, s.id)
		}
	}
	return ids, all[len(all)-1].id, len(all), nil
}

// linkSources: the objects of the list's kind that reach, over links
// confirmed at T and readable (LinkConfirmedAsOf + the link fence), an object
// whose as-of state satisfies the filter's condition. Resolved backwards: the
// last hop's kind's objects with history (bounded), their as-of states, the
// links into the ones that match, then each earlier hop — every step bounded
// by domain.ObjectsAsOfMaxResolved.
func (r *Reader) linkSources(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	rels *domain.RelationRegistry, c checked, a asOfSpec, lf linkFilter) ([]string, error) {
	last := lf.Hops[len(lf.Hops)-1]
	ids, err := kindEntities(ctx, tx, scope, c.Namespace, last.ToKind.ObjectPrefix(), a)
	if err != nil {
		return nil, err
	}
	states, err := r.statesAt(ctx, tx, scope, reg, rels, c.Namespace, ids, a, []string{lf.Cond.Prop.Name})
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, id := range ids {
		st, ok := states[id]
		if ok && st.Exists && st.View.Kind == last.ToKind.Kind && condsHold(st.View, []cond{lf.Cond}) {
			matched = append(matched, id)
		}
	}
	reach := map[string]bool{}
	tos := matched
	for h := len(lf.Hops) - 1; h >= 0; h-- {
		reach = map[string]bool{}
		if len(tos) == 0 {
			break
		}
		edges, err := linksOfRelation(ctx, tx, scope, c.Namespace, lf.Hops[h].Relation, tos, a, r.linkMode)
		if err != nil {
			return nil, err
		}
		for _, e := range edges {
			reach[e[0]] = true
		}
		tos = make([]string, 0, len(reach))
		for id := range reach {
			tos = append(tos, id)
		}
		sort.Strings(tos)
	}
	out := make([]string, 0, len(reach))
	for id := range reach {
		out = append(out, id)
	}
	return out, nil
}

// kindEntities lists the entities under prefix ("<kind>/…") that have a
// readable observation admitted by the view at T or a standing item value —
// the objects a link filter's condition can hold on. starts_with, not a
// range on entity_id: under a non-C collation punctuation does not order
// bytewise.
func kindEntities(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns, prefix string, a asOfSpec) ([]string, error) {
	b := &sqlb{scope: scope}
	t := b.arg(a.At) + "::timestamptz"
	pre := b.arg(prefix + "/")
	nsArg := b.arg(ns)
	sql := `SELECT k.entity_id FROM (SELECT DISTINCT entity_id FROM observations
			WHERE namespace_id = ` + nsArg + ` AND starts_with(entity_id, ` + pre + `)) k
		CROSS JOIN LATERAL (SELECT 1 FROM observations o WHERE o.namespace_id = ` + nsArg + ` AND o.entity_id = k.entity_id` +
		viewPredicate("o", t, a.View) + b.typedRowVisible("o.evidence_id", "o.classification") + ` LIMIT 1) admitted
		UNION
		SELECT DISTINCT r.entity_id FROM resolutions r JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
		WHERE r.namespace_id = ` + nsArg + ` AND starts_with(r.entity_id, ` + pre + `) AND ` + ResolutionAsOf("r", t)
	fence, fargs := textArrayFence(scope, "ki.classification", len(b.args))
	b.args = append(b.args, fargs...)
	sql += fence + ` LIMIT ` + fmt.Sprint(domain.ObjectsAsOfMaxResolved+1)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if len(ids) > domain.ObjectsAsOfMaxResolved {
		return nil, tooBroad("link filter's target kind")
	}
	sort.Strings(ids)
	return ids, nil
}

// linksOfRelation reads (from entity, to entity) of the relation's links
// confirmed at T and readable, optionally only those reaching one of to.
func linksOfRelation(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns, relation string, to []string, a asOfSpec, mode string) ([][2]string, error) {
	b := &sqlb{scope: scope}
	t := b.arg(a.At) + "::timestamptz"
	sql := `SELECT substr(l.from_ref, ` + entityRefLen + `), substr(l.to_ref, ` + entityRefLen + `) FROM links l
		WHERE l.namespace_id = ` + b.arg(ns) + ` AND l.relation = ` + b.arg(relation) +
		` AND starts_with(l.from_ref, '` + domain.RefPrefixEntity + `') AND starts_with(l.to_ref, '` + domain.RefPrefixEntity + `')`
	if to != nil {
		refs := make([]string, len(to))
		for i, id := range to {
			refs[i] = domain.EntityRef(id)
		}
		sql += ` AND l.to_ref = ANY(` + b.arg(refs) + `::text[])`
	}
	sql += ` AND ` + linkAdmittedAsOfIn("l", t, a.View, mode) + b.linkVisible("l") + ` LIMIT ` + fmt.Sprint(domain.ObjectsAsOfMaxResolved+1)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var e [2]string
		if err := rows.Scan(&e[0], &e[1]); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > domain.ObjectsAsOfMaxResolved {
		return nil, tooBroad("link filter")
	}
	return out, nil
}

// propValue is the view's value of a declared property.
// propOf returns the view's property name.
func propOf(v domain.ObjectView, name string) (domain.ObjectProperty, bool) {
	for _, p := range v.Properties {
		if p.Property == name {
			return p, true
		}
	}
	return domain.ObjectProperty{}, false
}

func propValue(v domain.ObjectView, name string) (domain.StatementValue, bool) {
	for _, p := range v.Properties {
		if p.Property == name {
			return p.Value, true
		}
	}
	return domain.StatementValue{}, false
}

// condsHold reports whether every condition holds on the view's values.
func condsHold(v domain.ObjectView, cs []cond) bool {
	for _, c := range cs {
		val, ok := propValue(v, c.Prop.Name)
		if c.Op == domain.ObjectOpIsNull {
			if ok {
				return false
			}
			continue
		}
		if !ok || !condHolds(val, c) {
			return false
		}
	}
	return true
}

func condHolds(v domain.StatementValue, c cond) bool {
	switch c.Op {
	case domain.ObjectOpIn:
		for _, x := range c.Values {
			if compareTyped(v, x) == 0 {
				return true
			}
		}
		return false
	case domain.ObjectOpPrefix:
		return strings.HasPrefix(v.Text, c.Values[0].Text)
	}
	d := compareTyped(v, c.Values[0])
	switch c.Op {
	case domain.ObjectOpEq:
		return d == 0
	case domain.ObjectOpNe:
		return d != 0
	case domain.ObjectOpLt:
		return d < 0
	case domain.ObjectOpLe:
		return d <= 0
	case domain.ObjectOpGt:
		return d > 0
	case domain.ObjectOpGe:
		return d >= 0
	}
	return false
}

// compareTyped orders two values of one declared type.
func compareTyped(a, b domain.StatementValue) int {
	switch a.Type {
	case "number":
		switch {
		case a.Number < b.Number:
			return -1
		case a.Number > b.Number:
			return 1
		}
		return 0
	case "date":
		return a.Date.Compare(b.Date)
	case "entity":
		return strings.Compare(a.EntityRef, b.EntityRef)
	case domain.ValueTypeDecimal:
		ar, aok := domain.DecimalRat(a.Decimal)
		br, bok := domain.DecimalRat(b.Decimal)
		if aok && bok {
			return ar.Cmp(br)
		}
		return strings.Compare(a.Decimal, b.Decimal)
	default:
		return strings.Compare(a.Text, b.Text)
	}
}

// viewKeys are the view's sort values in token form (nil = absent).
func viewKeys(c checked, v domain.ObjectView) []any {
	out := make([]any, len(c.OrderBy))
	for i, k := range c.OrderBy {
		if val, ok := propValue(v, k.Prop.Name); ok {
			out[i] = columnValue(val)
		}
	}
	return out
}

// keyValue converts a token-form sort value back to a typed value.
func keyValue(p prop, k any) (domain.StatementValue, bool) {
	if s, ok := k.(string); ok && p.Type == domain.ValueTypeDecimal { // columnValue renders a decimal as its text
		return domain.StatementValue{Predicate: p.Name, Type: p.Type, Decimal: s}, true
	}
	return typedValue(p, k)
}

// compareRowKeys orders two rows under the request's sort (absent last in
// either direction, entity id ascending last).
func compareRowKeys(c checked, ak []any, aid string, bk []any, bid string) int {
	for i, k := range c.OrderBy {
		av, aok := keyValue(k.Prop, ak[i])
		bv, bok := keyValue(k.Prop, bk[i])
		switch {
		case !aok && !bok:
			continue
		case !aok:
			return 1
		case !bok:
			return -1
		}
		d := compareTyped(av, bv)
		if k.Desc {
			d = -d
		}
		if d != 0 {
			return d
		}
	}
	return strings.Compare(aid, bid)
}

func sortViews(c checked, vs []domain.ObjectView) {
	sort.SliceStable(vs, func(i, j int) bool {
		return compareRowKeys(c, viewKeys(c, vs[i]), vs[i].EntityID, viewKeys(c, vs[j]), vs[j].EntityID) < 0
	})
}

// groupViews buckets the views by the group keys (absent = the empty key,
// ordered last) and computes each metric over the visible values.
func groupViews(c checked, vs []domain.ObjectView) ([]domain.ObjectGroup, bool, error) {
	type bucket struct {
		key   []domain.ObjectValue
		views []domain.ObjectView
	}
	buckets := map[string]*bucket{}
	var order []string
	for _, v := range vs {
		var key []domain.ObjectValue
		var sb strings.Builder
		for _, g := range c.GroupBy {
			val, ok := propValue(v, g.Name)
			if !ok {
				val = domain.StatementValue{}
			}
			key = append(key, domain.ObjectValue{Property: g.Name, Value: val})
			fmt.Fprintf(&sb, "%s|%v|%s\x00", val.Type, columnValue(val), val.EntityRef)
		}
		k := sb.String()
		if buckets[k] == nil {
			buckets[k] = &bucket{key: key}
			order = append(order, k)
		}
		buckets[k].views = append(buckets[k].views, v)
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := buckets[order[i]].key, buckets[order[j]].key
		for x := range a {
			av, bv := a[x].Value, b[x].Value
			switch {
			case av.Type == "" && bv.Type == "":
				continue
			case av.Type == "":
				return false
			case bv.Type == "":
				return true
			}
			if d := compareTyped(av, bv); d != 0 {
				return d < 0
			}
		}
		return false
	})
	var out []domain.ObjectGroup
	for i, k := range order {
		if i == domain.ObjectsMaxGroups {
			return out, true, nil
		}
		bk := buckets[k]
		g := domain.ObjectGroup{Key: bk.key}
		for _, m := range c.Metrics {
			if m.Currency { // ADR-0161 D9: one currency per bucket
				var units []any
				seen := map[string]bool{}
				for _, v := range bk.views {
					for _, p := range v.Properties {
						if p.Property == m.Prop.Name && p.Unit != "" && !seen[p.Unit] {
							seen[p.Unit] = true
							units = append(units, p.Unit)
						}
					}
				}
				if err := oneCurrency(m, units); err != nil {
					return nil, false, err
				}
			}
			g.Metrics = append(g.Metrics, metricOver(m, bk.views))
		}
		out = append(out, g)
	}
	return out, false, nil
}

func metricOver(m metric, vs []domain.ObjectView) domain.StatementValue {
	if m.Prop == nil {
		return domain.StatementValue{Type: "number", Number: float64(len(vs))}
	}
	var vals []domain.StatementValue
	for _, v := range vs {
		if val, ok := propValue(v, m.Prop.Name); ok {
			vals = append(vals, val)
		}
	}
	if len(vals) == 0 {
		return domain.StatementValue{}
	}
	switch {
	case vals[0].Type == domain.ValueTypeDecimal && (m.Fn == domain.ObjectMetricSum || m.Fn == domain.ObjectMetricAvg):
		// Exact, as the current read's NUMERIC arithmetic (ADR-0161 D2).
		xs := make([]string, len(vals))
		scale := 0
		for i, v := range vals {
			xs[i] = v.Decimal
			scale = max(scale, domain.DecimalScale(v.Decimal))
		}
		sum, err := domain.SumDecimals(xs)
		if err != nil {
			return domain.StatementValue{}
		}
		if m.Fn == domain.ObjectMetricAvg {
			r, ok := domain.DecimalRat(sum)
			if !ok {
				return domain.StatementValue{}
			}
			r.Quo(r, new(big.Rat).SetInt64(int64(len(vals))))
			if sum, ok = domain.RatDecimal(r, scale); !ok {
				return domain.StatementValue{}
			}
		}
		return domain.StatementValue{Predicate: m.Prop.Name, Type: domain.ValueTypeDecimal, Decimal: sum}
	case m.Fn == domain.ObjectMetricSum || m.Fn == domain.ObjectMetricAvg:
		var s float64
		for _, v := range vals {
			s += v.Number
		}
		if m.Fn == domain.ObjectMetricAvg {
			s /= float64(len(vals))
		}
		return domain.StatementValue{Predicate: m.Prop.Name, Type: "number", Number: s}
	default:
		best := vals[0]
		for _, v := range vals[1:] {
			d := compareTyped(v, best)
			if (m.Fn == domain.ObjectMetricMin && d < 0) || (m.Fn == domain.ObjectMetricMax && d > 0) {
				best = v
			}
		}
		return best
	}
}

// textArrayFence is the knowledge-item fence (classification text[]) as
// " AND …" with its arguments numbered after startIdx.
func textArrayFence(scope *domain.TagPredicate, col string, startIdx int) (string, []any) {
	return sqlfence.TextArray(col).Where(scope, startIdx)
}
