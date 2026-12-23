package objects

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// The batched point-in-time read (ADR-0161 D6, revision 4; owner decision
// 2026-11-20, ADR-0165 review finding 2): for (entity, T) pairs, each entity's
// properties, confirmed links, events by role and series windows as of its own
// T in one view, fenced under the requester's scope. It is readHistory +
// assemble — the point read's code — over many pairs per statement, and the
// series windows go through Summarize, so a batch item equals the point read of
// its pair by construction (pinned by TestPg_A1_I8_…).
//
// Size: at most ObjectsBatchMaxPairs pairs per request (more is refused naming
// the limit); answered in pages of PageSize pairs, the page token bound to the
// pair set, view and windows (only PageSize may change between pages).

// ObjectsBatchMaxEvents bounds the events one batch item returns; an item
// with more in its window is refused (never truncated silently).
const ObjectsBatchMaxEvents = 1000

type batchToken struct {
	Hash   string `json:"h"`
	Offset int    `json:"o"`
}

func batchHash(req domain.ObjectsBatchRequest) string {
	req.Namespace = orDefault(req.Namespace)
	req.PageSize, req.PageToken = 0, ""
	raw, _ := json.Marshal(req) // plain data; always marshals
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// checkBatch validates a batch request; it returns the page's offset and size.
func checkBatch(req domain.ObjectsBatchRequest) (int, int, error) {
	if _, err := historyViewWithDelays(req.View, req.Unrecorded, req.AvailabilityDelays); err != nil {
		return 0, 0, err
	}
	if len(req.Pairs) == 0 {
		return 0, 0, invalid("pairs: at least one (entity, T) pair")
	}
	if len(req.Pairs) > domain.ObjectsBatchMaxPairs {
		return 0, 0, invalid("pairs: %d pairs is over the size limit of %d per request; split the request",
			len(req.Pairs), domain.ObjectsBatchMaxPairs)
	}
	for i, p := range req.Pairs {
		if p.EntityID == "" || p.At.IsZero() {
			return 0, 0, invalid("pairs[%d]: an entity id and a time are required", i)
		}
	}
	if req.EventWindow < 0 {
		return 0, 0, invalid("event_window must not be negative")
	}
	if len(req.Series) > domain.ObjectsBatchMaxSeries {
		return 0, 0, invalid("series: %d windows, at most %d", len(req.Series), domain.ObjectsBatchMaxSeries)
	}
	for i, s := range req.Series {
		if s.Property == "" {
			return 0, 0, invalid("series[%d]: a property is required", i)
		}
		if err := checkWindow(s.Window, fmt.Sprintf("series[%d]", i)); err != nil {
			return 0, 0, err
		}
	}
	size := req.PageSize
	switch {
	case size == 0:
		size = domain.ObjectsBatchDefaultPageSize
	case size < 0 || size > domain.ObjectsBatchMaxPageSize:
		return 0, 0, invalid("page_size %d: 1 to %d (0 = %d)", size, domain.ObjectsBatchMaxPageSize, domain.ObjectsBatchDefaultPageSize)
	}
	off := 0
	if req.PageToken != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.PageToken)
		var tb batchToken
		if err != nil || json.Unmarshal(raw, &tb) != nil || tb.Offset <= 0 || tb.Offset >= len(req.Pairs) {
			return 0, 0, invalid("page_token is malformed")
		}
		if tb.Hash != batchHash(req) {
			return 0, 0, invalid("page_token was issued for a different request (only page_size may change between pages)")
		}
		off = tb.Offset
	}
	return off, size, nil
}

// Batch answers one page of a batched point-in-time read.
func (r *Reader) Batch(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectsBatchRequest) (_ domain.ObjectsBatchResult, err error) {
	ctx, obs := r.startRead(ctx, shapeBatch, batchView(req))
	defer func() { obs.done(ctx, err) }()
	if scope == nil {
		return domain.ObjectsBatchResult{}, domain.ErrQueryScopeMissing
	}
	// RequireTags is applied by the enforcing seam (authz.RequireTags) as
	// part of the predicate. A scope that does not carry them was not
	// narrowed: refuse rather than read wider than the caller asked
	// (ADR-2110, CAMBR-TK327).
	for _, t := range req.RequireTags {
		if scope.Bypass || !slices.Contains(scope.RequiredTags, t) {
			return domain.ObjectsBatchResult{}, invalid("require_tags: the read scope is not limited to %q", t)
		}
	}
	off, size, err := checkBatch(req)
	if err != nil {
		return domain.ObjectsBatchResult{}, err
	}
	view, _ := historyViewWithDelays(req.View, req.Unrecorded, req.AvailabilityDelays) // checked by checkBatch
	pubView, unrecorded := publicView(view)
	ns := orDefault(req.Namespace)
	end := min(off+size, len(req.Pairs))
	page := req.Pairs[off:end]
	out := domain.ObjectsBatchResult{View: pubView, Unrecorded: unrecorded, DeclVersion: r.kinds.KindsFor(ns).Version(), Items: make([]domain.ObjectsBatchItem, len(page))}
	if end < len(req.Pairs) {
		raw, _ := json.Marshal(batchToken{Hash: batchHash(req), Offset: end}) // plain data
		out.NextPageToken = base64.RawURLEncoding.EncodeToString(raw)
	}

	// Each pair is answered under its view's declarations: in the observed
	// view those in force at its own T, in the others today's (ADR-0161 D6
	// revision 8; the item states that DeclVersion). Group the page's pairs
	// by declarations and kind (each kind has its own series predicates); a
	// pair whose entity is not a table object at its T is answered not found.
	type ref struct {
		i    int
		spec domain.KindSpec
	}
	type group struct {
		reg  *domain.KindRegistry
		rels *domain.RelationRegistry
		refs []ref
	}
	type groupKey struct {
		decl *domain.KindRegistry
		kind string
	}
	byKind := map[groupKey]*group{}
	var keys []groupKey
	for i, p := range page {
		reg, rels := r.declarationsAt(ns, p.At.UTC(), view)
		out.Items[i] = domain.ObjectsBatchItem{EntityID: p.EntityID, At: p.At.UTC(), DeclVersion: reg.Version()}
		spec, ok := reg.ObjectKind(p.EntityID)
		if !ok || !spec.Table {
			continue
		}
		obs.resolved(ns, spec.Kind)
		k := groupKey{reg, spec.Kind}
		g, seen := byKind[k]
		if !seen {
			g = &group{reg: reg, rels: rels}
			byKind[k] = g
			keys = append(keys, k)
		}
		g.refs = append(g.refs, ref{i, spec})
	}
	err = r.read(ctx, func(tx pgx.Tx) error {
		for _, k := range keys {
			g := byKind[k]
			refs, reg, rels := g.refs, g.reg, g.rels
			spec := refs[0].spec
			pairs := make([]histPair, len(refs))
			for j, rf := range refs {
				pairs[j] = histPair{Entity: page[rf.i].EntityID, At: page[rf.i].At.UTC()}
			}
			raws, err := readHistory(ctx, tx, scope, reg, ns, pairs, histOpts{View: view, Links: true, LinkMode: r.linkMode, Conf: hasFreshness(spec)})
			if err != nil {
				return err
			}
			var events [][]domain.ObjectBatchEvent
			if req.EventWindow > 0 {
				if events, err = readEventsByRole(ctx, tx, scope, ns, pairs, view, req.EventWindow); err != nil {
					return err
				}
			}
			series := make([][]domain.ObjectSeries, len(pairs))
			for _, s := range req.Series {
				vs, ok := spec.Predicates[s.Property]
				if !ok || vs.EffectiveTemporal() != domain.TemporalSeries {
					continue // not a series property of this kind: no window for its pairs
				}
				pts, err := readSeriesPoints(ctx, tx, scope, ns, pairs, view, s.Property, vs.Type, s.Window)
				if err != nil {
					return err
				}
				for j := range pairs {
					series[j] = append(series[j], seriesOf(s.Property, s.Window, pts[j], additiveProp(vs), false))
				}
			}
			// ADR-0161 D12: each pair's erased inputs, as the point read reports them.
			erased, err := readErasedInputsPairs(ctx, tx, scope, ns, pairs, view)
			if err != nil {
				return err
			}
			for j, rf := range refs {
				st := assemble(spec, reg, rels, ns, pairs[j].Entity, raws[j], asOfSpec{At: pairs[j].At, View: view}, nil)
				it := &out.Items[rf.i]
				if !st.Exists {
					if len(erased[j]) > 0 {
						// Everything the reader could have seen at T was erased:
						// the report, not "never existed" (GetAsOf's answer).
						it.Found, it.Kind, it.ErasedInputs = true, spec.Kind, erased[j]
					}
					continue
				}
				it.Found, it.Kind = true, spec.Kind
				it.ErasedInputs = erased[j]
				it.Properties = st.View.Properties
				it.Links = append(append([]domain.ObjectLink{}, st.View.Aliases...), st.View.Links...)
				if events != nil {
					it.Events = events[j]
				}
				it.Series = series[j]
			}
		}
		return nil
	})
	if err != nil {
		return domain.ObjectsBatchResult{}, err
	}
	return out, nil
}

// readEventsByRole reads, per pair, the events the entity took part in with
// event time in (T − window, T], admitted by the view at T and readable, one
// entry per role, newest first.
func readEventsByRole(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair,
	view string, window time.Duration) ([][]domain.ObjectBatchEvent, error) {
	out := make([][]domain.ObjectBatchEvent, len(pairs))
	for start := 0; start < len(pairs); start += historyChunk {
		end := min(start+historyChunk, len(pairs))
		b := &sqlb{scope: scope}
		sql := b.pairsCTE(pairs[start:end]) + `
			SELECT p.ord, ev.id, ev.event_type, r.role, ev.occurred_at, COALESCE('ev_' || ev.evidence_id::text, '')
			FROM p JOIN event_roles r ON r.entity_id = p.entity
			JOIN events ev ON ev.id = r.event_id AND ev.namespace_id = ` + b.arg(ns) + `
			WHERE ev.occurred_at > p.t - ` + b.arg(window.Microseconds()) + `::bigint * interval '1 microsecond' AND ev.occurred_at <= p.t` +
			viewPredicate("ev", "p.t", view) + b.typedRowVisible("ev.evidence_id", "ev.classification") + `
			ORDER BY p.ord, ev.occurred_at DESC, ev.id DESC, r.role`
		rows, err := tx.Query(ctx, sql, b.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ord int64
			var e domain.ObjectBatchEvent
			if err := rows.Scan(&ord, &e.EventID, &e.EventType, &e.Role, &e.At, &e.EvidenceID); err != nil {
				rows.Close()
				return nil, err
			}
			e.At = e.At.UTC()
			i := start + int(ord) - 1
			out[i] = append(out[i], e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, es := range out {
		if len(es) > ObjectsBatchMaxEvents {
			return nil, fmt.Errorf("%w: an entity took part in more than %d events in the event window; shorten it",
				domain.ErrCannotExpress, ObjectsBatchMaxEvents)
		}
	}
	return out, nil
}
