package objects

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// As-of object reads (ADR-0161 D6, owner decision 2026-11-20): the answer of
// GetObject / ListObjects as of a time T in a history view, computed from the
// typed rows by the same Current over the view's candidate set — no history
// table, no second store; objects_<kind> stays the current-state projection.
//
// Access differs from the current read on purpose: the object table holds the
// winner computed over ALL rows and hides it from a reader who may not see it;
// an as-of read fences every candidate first (history.go), so the winner, the
// conflicts, the alternatives and the object's existence are what the reader
// would get if the hidden rows did not exist (ADR-0161 A1, ADR-0128 D12 over the
// fenced candidates — never the current row's vis_classes).
//
// Declarations: an observed as-of answer is computed under the declarations in
// force at T (ADR-0161 D6; ENG-2417), loaded from the append-only
// ontology_declarations history (domain.DeclarationHistory); a reconstructed
// or known answer under today's declarations (D6 revision 8; ENG-2618).
// DeclVersion states which version that was. In the observed view a property
// declared after T is not part of the answer and an authority-order or
// freshness change made after T does not apply to it; in the other two both do. The
// characteristic evaluations shown beside a value are those recorded by T
// (each names the characteristic version it was judged under). Units: D2
// converts at ingest, so a typed row carries its stored unit, and the declared
// unit comes with the declarations at T — no unit catalogue is consulted here.

// asOfSpec is a validated as-of request.
type asOfSpec struct {
	At     time.Time
	View   string
	Window *domain.ObjectTimeWindow
}

// checkAsOf validates the time, view and event window of an as-of request.
func checkAsOf(a domain.ObjectAsOf) (asOfSpec, error) {
	if a.At.IsZero() {
		return asOfSpec{}, invalid("as_of: a time is required")
	}
	view, err := historyView(a.View, a.Unrecorded)
	if err != nil {
		return asOfSpec{}, fmt.Errorf("as_of: %w", err)
	}
	// View is the internal history view: the known view carries its
	// unrecorded option (publicView splits them for the answer).
	s := asOfSpec{At: a.At.UTC(), View: view}
	if w := a.EventWindow; w != nil {
		if w.From.IsZero() || w.To.IsZero() || !w.From.Before(w.To) {
			return asOfSpec{}, invalid("as_of: event_window needs from < to")
		}
		s.Window = &domain.ObjectTimeWindow{From: w.From.UTC(), To: w.To.UTC()}
	}
	return s, nil
}

// checkAsOfList is the bound rule of an as-of list (owner decision, review F2):
// it must carry an entity set, a link filter or an event window, each of which
// resolves through the history indexes.
func checkAsOfList(q domain.ObjectsQuery, spec domain.KindSpec) (asOfSpec, []string, error) {
	a, err := checkAsOf(*q.AsOf)
	if err != nil {
		return a, nil, err
	}
	if len(q.AsOf.Entities) == 0 && len(q.Links) == 0 && a.Window == nil {
		return a, nil, fmt.Errorf("%w: an as-of list needs a bound — an entity set (as_of.entities), a link filter "+
			"(links) or an event window (as_of.event_window); an unbounded list as of a time cannot be answered "+
			"from history without a history table (ADR-0161 D6). Read one object with GetObject as of the time instead",
			domain.ErrCannotExpress)
	}
	if len(q.AsOf.Entities) > domain.ObjectsAsOfMaxEntities {
		return a, nil, invalid("as_of.entities: %d ids, at most %d", len(q.AsOf.Entities), domain.ObjectsAsOfMaxEntities)
	}
	prefix := spec.ObjectPrefix() + "/"
	ents := dedupeKeepOrder(q.AsOf.Entities)
	for _, e := range ents {
		if !strings.HasPrefix(e, prefix) || len(e) == len(prefix) {
			return a, nil, invalid("as_of.entities: %q is not an id of kind %q (want %s<id>)", e, spec.Kind, prefix)
		}
	}
	return a, ents, nil
}

func dedupeKeepOrder(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (a asOfSpec) answer(bound string) *domain.ObjectAsOfAnswer {
	view, unrecorded := publicView(a.View)
	return &domain.ObjectAsOfAnswer{At: a.At, View: view, Unrecorded: unrecorded, Bound: bound, EventWindow: a.Window}
}

// seriesPreds lists spec's series properties (never candidates of Current).
func seriesPreds(spec domain.KindSpec) []string {
	var out []string
	for p, vs := range spec.Predicates {
		if vs.EffectiveTemporal() == domain.TemporalSeries {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// asOfState is one object's as-of answer before its sections are rendered.
type asOfState struct {
	Exists bool
	View   domain.ObjectView
}

// assemble renders one pair's history as an object view: Current over the
// fenced candidates, alternatives among them, links, mint, and the existence
// rule (ADR-0128 D12 over fenced candidates): the entity was minted by T (or
// has no handle) and the reader may read its mint, one of its declared
// property values (a series point included), or one of its links. Extras
// never make an object exist.
func assemble(spec domain.KindSpec, reg *domain.KindRegistry, rels *domain.RelationRegistry, ns, entityID string,
	raw histRaw, a asOfSpec, overwritten map[string]time.Time) asOfState {
	v := domain.ObjectView{EntityID: entityID, Kind: spec.Kind, Namespace: ns, DeclVersion: reg.Version()}
	st := Current(spec, raw.Cands)
	if hasFreshness(spec) { // ADR-0161 D9, judged at the as-of time
		ApplyConfirmations(spec, &st, raw.Conf)
		Freshen(spec, &st, a.At)
	}
	byPred := map[string][]Candidate{}
	for _, c := range raw.Cands {
		if vs, ok := spec.Predicates[c.Predicate]; ok && ValueOrClear(vs, c) {
			byPred[c.Predicate] = append(byPred[c.Predicate], c)
		}
	}
	for _, p := range declaredProps(spec) {
		w, ok := st.Props[p.Name]
		if !ok {
			continue
		}
		op := objectProperty(p.Name, w)
		op.Stale, op.Age = w.Stale, w.Age
		if isKnownView(a.View) { // ADR-0161 D6 revision 7: when it was known, and why
			op.KnownAt, op.KnownBasis = knownOf(w.Candidate, a.At, a.View)
			if w.SourceRecordedAt != nil {
				r := *w.SourceRecordedAt
				op.SourceRecordedAt = &r
			}
		}
		if a.Window != nil {
			if since, ok := overwritten[w.Source+"\x00"+p.Name]; ok && w.At.Before(since) {
				op.PreConnectionLastValue = true
			}
		}
		if w.Conflict {
			alts := []Candidate{}
			for _, c := range BestBySource(byPred[p.Name], spec.Predicates[p.Name].Authority) {
				if c.Source != w.Source && !SameValue(c.Value, w.Value) {
					alts = append(alts, c)
				}
			}
			sort.Slice(alts, func(i, j int) bool {
				if !alts[i].At.Equal(alts[j].At) {
					return alts[i].At.After(alts[j].At)
				}
				return alts[i].ID > alts[j].ID
			})
			for _, c := range alts {
				op.Alternatives = append(op.Alternatives, domain.ObjectAlternative{Value: c.Value, At: c.At, Source: c.Source, EvidenceID: c.EvidenceID})
			}
			op.Conflict = len(op.Alternatives) > 0
		}
		if w.AppliedAt.After(v.UpdatedAt) {
			v.UpdatedAt = w.AppliedAt
		}
		if w.Stale { // fresher values of other sources (D9), among the fenced candidates
			winnerConf, hasWinner := raw.Conf[w.Source]
			for _, c := range BestBySource(byPred[p.Name], spec.Predicates[p.Name].Authority) {
				at, ok := raw.Conf[c.Source]
				if c.Source == w.Source || !ok || (hasWinner && !at.After(winnerConf)) {
					continue
				}
				dup := false
				for _, x := range op.Alternatives {
					dup = dup || x.Source == c.Source
				}
				if !dup {
					op.Alternatives = append(op.Alternatives, domain.ObjectAlternative{Value: c.Value, At: c.At, Source: c.Source, EvidenceID: c.EvidenceID})
				}
			}
		}
		v.Properties = append(v.Properties, op)
	}
	// Clears (ADR-0161 D6) among the fenced candidates: no value, shown as
	// "cleared at T (source S)", never existence.
	for _, p := range declaredProps(spec) {
		if c, ok := st.Cleared[p.Name]; ok {
			v.Cleared = append(v.Cleared, domain.ObjectCleared{Property: p.Name, At: c.At, Source: c.Source, EvidenceID: c.EvidenceID})
		}
	}
	extras := make([]string, 0, len(st.Extra))
	for k := range st.Extra {
		extras = append(extras, k)
	}
	sort.Strings(extras)
	for _, k := range extras {
		v.Extras = append(v.Extras, objectProperty(k, st.Extra[k]))
	}
	for _, l := range raw.Links {
		tl := typedLink(reg, rels, entityID, l)
		if tl.Family == domain.LinkFamilyIdentity {
			v.Aliases = append(v.Aliases, tl)
		} else {
			v.Links = append(v.Links, tl)
		}
	}
	if raw.MintVisible && raw.Minted {
		t := raw.CreatedAt
		v.CreatedAt, v.FirstSeenEvidence = &t, raw.FirstSeen
	}
	minted := !raw.HasHandle || raw.Minted
	if isKnownView(a.View) {
		// Known view (D6 revision 7): a history fill mints entities long after
		// T, so an entity exists at T when it has a counted row (a value, a
		// series point or a confirmed link counted at T), whenever it was minted.
		minted = minted || len(raw.Cands) > 0 || len(raw.Links) > 0
	}
	// A readable value of a series property is a value too (D12 "one of its
	// values"): the candidates carry each series predicate's latest admitted
	// row per source, which Current never projects.
	seriesValue := false
	for _, c := range raw.Cands {
		if vs, ok := spec.Predicates[c.Predicate]; ok && vs.EffectiveTemporal() == domain.TemporalSeries && c.Value.Type == vs.Type {
			seriesValue = true
			break
		}
	}
	visible := (raw.HasHandle && raw.MintVisible) || len(v.Properties) > 0 || len(v.Links) > 0 || len(v.Aliases) > 0 || seriesValue
	v.Lifecycle = lifecycleOf(spec, v.Properties)
	fillDeclaredUnits(spec, &v)
	return asOfState{Exists: minted && visible, View: v}
}

func objectProperty(name string, w Property) domain.ObjectProperty {
	applied := w.AppliedAt
	op := domain.ObjectProperty{Property: name, Value: w.Value, At: w.At, Source: w.Source, EvidenceID: w.EvidenceID,
		Conflict: w.Conflict, LearnedAt: w.LearnedAt, MappingRevision: w.MappingRevision, Measurement: w.Measurement,
		Unit: w.Unit, HistoryLoad: w.HistoryLoad}
	if !applied.IsZero() {
		op.AppliedAt = &applied
	}
	return op
}

// GetAsOf answers GetObject as of asOf.At in asOf.View (a point read: always
// allowed). Not found has GetObject's meaning, judged at T over the fenced
// candidates.
func (r *Reader) GetAsOf(ctx context.Context, scope *domain.TagPredicate, namespace, entityID string, asOf domain.ObjectAsOf) (_ domain.ObjectView, err error) {
	ctx, obs := r.startRead(ctx, shapePoint, asOfView(asOf.View, asOf.Unrecorded))
	defer func() { obs.done(ctx, err) }()
	if scope == nil {
		return domain.ObjectView{}, domain.ErrQueryScopeMissing
	}
	a, err := checkAsOf(asOf)
	if err != nil {
		return domain.ObjectView{}, err
	}
	ns := orDefault(namespace)
	reg, rels := r.declarationsAt(ns, a.At, a.View)
	spec, ok := reg.ObjectKind(entityID)
	if !ok || !spec.Table {
		return domain.ObjectView{}, domain.ErrObjectNotFound
	}
	obs.resolved(ns, spec.Kind)
	var view domain.ObjectView
	err = r.read(ctx, func(tx pgx.Tx) error {
		raws, err := readHistory(ctx, tx, scope, reg, ns, []histPair{{Entity: entityID, At: a.At}},
			histOpts{View: a.View, Window: a.Window, Links: true, LinkMode: r.linkMode, Conf: hasFreshness(spec)})
		if err != nil {
			return err
		}
		var overwritten map[string]time.Time
		if a.Window != nil {
			if overwritten, err = overwrittenSince(ctx, tx, spec.Kind); err != nil {
				return err
			}
		}
		st := assemble(spec, reg, rels, ns, entityID, raws[0], a, overwritten)
		// ADR-0161 D12: the inputs the view admitted at T that were erased since.
		erased, err := readErasedInputs(ctx, tx, scope, ns, entityID, a)
		if err != nil {
			return err
		}
		if !st.Exists {
			if len(erased) == 0 {
				return domain.ErrObjectNotFound
			}
			// Everything the reader could have seen at T was erased: the
			// answer is the report, not "never existed".
			view = domain.ObjectView{EntityID: entityID, Kind: spec.Kind, Namespace: ns, ErasedInputs: erased}
			return nil
		}
		view = st.View
		view.ErasedInputs = erased
		if err := readConformance(ctx, tx, ns, entityID, &a.At, &view); err != nil {
			return err
		}
		if view.Series, err = readSeriesSection(ctx, tx, scope, spec, ns, entityID, a.View, a.At); err != nil {
			return err
		}
		return readTimelineAsOf(ctx, tx, scope, ns, entityID, a, &view)
	})
	if errors.Is(err, domain.ErrObjectNotFound) {
		return domain.ObjectView{}, domain.ErrObjectNotFound
	}
	if err != nil {
		return domain.ObjectView{}, err
	}
	view.AsOf = a.answer(domain.ObjectBoundPoint)
	view.Evidence = citedEvidence(view)
	return view, nil
}

// readTimelineAsOf is readTimeline as of T in the view: the latest events the
// object took part in and the latest recorded values, each admitted by the
// view at T and visible by its own evidence and row classification.
func readTimelineAsOf(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns, entityID string, a asOfSpec, view *domain.ObjectView) error {
	b := &sqlb{scope: scope}
	t := b.arg(a.At)
	sql := `SELECT ev.id, ev.event_type, ev.occurred_at, COALESCE('ev_' || ev.evidence_id::text, '') FROM events ev
		WHERE ev.namespace_id = ` + b.arg(ns) + ` AND EXISTS (SELECT 1 FROM event_roles r WHERE r.event_id = ev.id AND r.entity_id = ` + b.arg(entityID) + `)` +
		viewPredicate("ev", t+"::timestamptz", a.View)
	if a.Window != nil {
		sql += " AND ev.occurred_at >= " + b.arg(a.Window.From) + " AND ev.occurred_at < " + b.arg(a.Window.To)
	}
	sql += b.typedRowVisible("ev.evidence_id", "ev.classification") + ` ORDER BY ev.occurred_at DESC, ev.id DESC LIMIT ` + fmt.Sprint(getTimelineEvents)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	var entries []domain.ObjectTimelineEntry
	var eventIDs []string
	for rows.Next() {
		e := domain.ObjectTimelineEntry{Kind: domain.ObjectTimelineEvent}
		if err := rows.Scan(&e.EventID, &e.EventType, &e.At, &e.EvidenceID); err != nil {
			rows.Close()
			return err
		}
		e.At = e.At.UTC()
		entries = append(entries, e)
		eventIDs = append(eventIDs, e.EventID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(eventIDs) > 0 {
		roles, err := eventRoles(ctx, tx, eventIDs)
		if err != nil {
			return err
		}
		for i := range entries {
			entries[i].Roles = roles[entries[i].EventID]
		}
	}
	b = &sqlb{scope: scope}
	t = b.arg(a.At)
	sql = `SELECT o.predicate, o.value_type, o.value_date, o.value_number, o.value_text, o.value_entity_id, o.value_decimal::text, o.occurred_at, COALESCE('ev_' || o.evidence_id::text, '')
		FROM observations o WHERE o.namespace_id = ` + b.arg(ns) + ` AND o.entity_id = ` + b.arg(entityID) +
		viewPredicate("o", t+"::timestamptz", a.View)
	if a.Window != nil {
		sql += " AND o.occurred_at >= " + b.arg(a.Window.From) + " AND o.occurred_at < " + b.arg(a.Window.To)
	}
	sql += b.typedRowVisible("o.evidence_id", "o.classification") + ` ORDER BY o.occurred_at DESC, o.id DESC LIMIT ` + fmt.Sprint(getTimelineChanges)
	rows, err = tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c Candidate
		if err := scanValue(rows, &c, func(v ...any) []any { return append(v, &c.At, &c.EvidenceID) }); err != nil {
			return err
		}
		entries = append(entries, domain.ObjectTimelineEntry{Kind: domain.ObjectTimelineProperty, At: c.At,
			Property: c.Predicate, Value: c.Value, EvidenceID: c.EvidenceID})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].At.After(entries[j].At) })
	view.Timeline = entries
	return nil
}

// eventRoles reads the roles of events.
func eventRoles(ctx context.Context, tx pgx.Tx, eventIDs []string) (map[string]map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT event_id, role, entity_id FROM event_roles WHERE event_id = ANY($1) ORDER BY event_id, role, entity_id`, eventIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := map[string]map[string]string{}
	for rows.Next() {
		var id, role, ent string
		if err := rows.Scan(&id, &role, &ent); err != nil {
			return nil, err
		}
		if roles[id] == nil {
			roles[id] = map[string]string{}
		}
		roles[id][role] = ent
	}
	return roles, rows.Err()
}
