package objects

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/sqlfence"
)

// History reads (ADR-0161 D6): the candidates of a set of (entity, T) pairs in
// one history view, every candidate fenced IN the statement that reads it, so a
// row the reader may not see never reaches Current — exactly as if it did not
// exist (A1). One statement per candidate family per chunk of pairs: the point
// read (GetObjectAsOf), the as-of list and the batched read are the same code
// over one pair or many.
//
// Views, rendered by viewPredicate over a typed row aliased a and a T
// expression t (the pair's p.t):
//
//	observed       a.created_at <= t AND learned(a) <= t AND no retirement
//	               interval of a.source_ref covers t (NotRetiredAt)
//	reconstructed  learned(a) <= t AND a.source_ref is not retired as
//	               'superseded' now AND no 'source_deleted' interval covers t,
//	               a deletion counting from its tombstone's learned time (the
//	               reconciler names the tombstone evidence in retired_by;
//	               another retirer's entry counts from its own time)
//	current ("")   NotRetired (the object tables' rule; series of GetObject)
//
// learned(a) is COALESCE(a.learned_at, a.created_at): a pre-migration row whose
// receipt time is unknown (D11: never guessed) counts as learned no later than
// it was applied — the only bound history gives — so an as-of read never shows
// it before it was written.

// viewCurrent is the internal current view (T = now, the object tables' rule).
const viewCurrent = ""

func learnedExpr(a string) string { return "COALESCE(" + a + ".learned_at, " + a + ".created_at)" }

// viewPredicate renders the history view on the typed row aliased a at the T
// expression t, as " AND …".
func viewPredicate(a, t, view string) string {
	switch view {
	case domain.ObjectViewObserved:
		return " AND " + a + ".created_at <= " + t + " AND " + learnedExpr(a) + " <= " + t +
			" AND (" + neverRetired(a) + " OR TRUE" + NotRetiredAt(a, t) + ")"
	case domain.ObjectViewReconstructed:
		return " AND " + learnedExpr(a) + " <= " + t +
			` AND NOT EXISTS (SELECT 1 FROM typed_row_retirements rt
			WHERE rt.namespace_id = ` + a + `.namespace_id AND rt.source_ref = ` + a + `.source_ref
			  AND rt.reinstated_at IS NULL AND rt.reason = '` + domain.RetireSuperseded + `')
		  AND (` + neverRetired(a) + ` OR NOT EXISTS (SELECT 1 FROM (SELECT rl.kind, rl.reason FROM typed_row_retirement_log rl
			LEFT JOIN evidence tomb ON rl.kind = 'retire' AND rl.reason = '` + domain.RetireSourceDeleted + `' AND tomb.id = rl.retired_by
			WHERE rl.namespace_id = ` + a + `.namespace_id AND rl.source_ref = ` + a + `.source_ref
			  AND COALESCE(tomb.ingested_at, rl.at) <= ` + t + `
			ORDER BY COALESCE(tomb.ingested_at, rl.at) DESC, rl.id DESC LIMIT 1) last_rl
			WHERE last_rl.kind = 'retire' AND last_rl.reason = '` + domain.RetireSourceDeleted + `'))`
	default:
		return NotRetired(a)
	}
}

// neverRetired renders "the row's source_ref was never retired": no
// typed_row_retirements row, the current state every retirement-log entry's
// ref has (RetireRows writes both in one statement; migration 0070 copied the
// log from it). A cheap primary-key probe in front of the per-row interval
// check (NotRetiredAt's ORDER BY … LIMIT 1, which no planner decorrelates), so
// the interval is evaluated only for the few rows that were ever retired.
func neverRetired(a string) string {
	return `NOT EXISTS (SELECT 1 FROM typed_row_retirements rt0
		WHERE rt0.namespace_id = ` + a + `.namespace_id AND rt0.source_ref = ` + a + `.source_ref)`
}

// ResolutionAsOf renders "the resolution row aliased a was the standing one at
// the T expression t" — the knowledge plane's as-of rule (the query plane's
// QueryAsOf renders the same predicate), reused for the knowledge-item
// candidates of an as-of object read (ADR-0161 D6).
func ResolutionAsOf(a, t string) string {
	return a + ".system_from <= " + t + " AND (" + a + ".system_to IS NULL OR " + a + ".system_to > " + t + ")"
}

// LinkConfirmedAsOf renders "the link aliased a was a confirmed, unretracted
// link at the T expression t, valid at t": recorded by t, not retracted by t,
// and confirmed then — its state, or for a link retracted since, the state it
// had before (links.prior_state, migration 0073; a row retracted before that
// column existed has none and is not counted: fail-closed).
func LinkConfirmedAsOf(a, t string) string {
	return a + ".recorded_at <= " + t +
		" AND (" + a + ".retracted_at IS NULL OR " + a + ".retracted_at > " + t + ")" +
		" AND (" + a + ".state = '" + domain.LinkStateConfirmed + "' OR (" + a + ".state = '" + domain.LinkStateRetracted +
		"' AND " + a + ".prior_state = '" + domain.LinkStateConfirmed + "'))" +
		" AND (" + a + ".valid_from IS NULL OR " + a + ".valid_from <= " + t + ")" +
		" AND (" + a + ".valid_to IS NULL OR " + a + ".valid_to > " + t + ")"
}

// histPair is one (entity, T) of a history read; Ord is its 1-based position.
type histPair struct {
	Entity string
	At     time.Time
}

// pairsCTE binds pairs and renders the CTE p(entity, t, ord).
func (b *sqlb) pairsCTE(pairs []histPair) string {
	ents := make([]string, len(pairs))
	ts := make([]time.Time, len(pairs))
	for i, p := range pairs {
		ents[i], ts[i] = p.Entity, p.At.UTC()
	}
	return "WITH p AS (SELECT x.entity, x.t, x.ord FROM unnest(" + b.arg(ents) + "::text[], " + b.arg(ts) +
		"::timestamptz[]) WITH ORDINALITY AS x(entity, t, ord))"
}

// histRaw is what history offers one pair: its fenced candidates, links and
// mint.
type histRaw struct {
	Cands []Candidate
	Links []rawLink
	// HasHandle: the entity has an entities row; Minted: created by T;
	// MintVisible: the reader may read the mint (evidence narrowed by the
	// minting row's classification, ADR-0158 D4).
	HasHandle   bool
	Minted      bool
	MintVisible bool
	CreatedAt   time.Time
	FirstSeen   string
	// Conf is each source's latest confirmation of the entity by T (its
	// admitted, readable deliveries' learned time), read when histOpts.Conf.
	Conf map[string]time.Time
}

type rawLink struct {
	domain.ObjectLink
	From, To string
}

// histOpts selects what a history read fetches.
type histOpts struct {
	View   string
	Window *domain.ObjectTimeWindow
	Links  bool
	// Conf reads the sources' confirmations (freshness, ADR-0161 D9).
	Conf bool
}

// readHistory reads every pair's candidates (and links and mint) in view, in
// chunks; the result is indexed like pairs.
func readHistory(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	ns string, pairs []histPair, o histOpts) ([]histRaw, error) {
	out := make([]histRaw, len(pairs))
	for start := 0; start < len(pairs); start += historyChunk {
		end := min(start+historyChunk, len(pairs))
		chunk := pairs[start:end]
		if err := readObservationCands(ctx, tx, scope, ns, chunk, o, out[start:end]); err != nil {
			return nil, fmt.Errorf("objects: as-of observations: %w", err)
		}
		if err := readItemCands(ctx, tx, scope, reg, ns, chunk, o, out[start:end]); err != nil {
			return nil, fmt.Errorf("objects: as-of items: %w", err)
		}
		if err := readMints(ctx, tx, scope, ns, chunk, out[start:end]); err != nil {
			return nil, fmt.Errorf("objects: as-of mints: %w", err)
		}
		if o.Links {
			if err := readLinksAsOf(ctx, tx, scope, ns, chunk, out[start:end]); err != nil {
				return nil, fmt.Errorf("objects: as-of links: %w", err)
			}
		}
		if o.Conf {
			if err := readConfirmationsAsOf(ctx, tx, scope, ns, chunk, o.View, out[start:end]); err != nil {
				return nil, fmt.Errorf("objects: as-of confirmations: %w", err)
			}
		}
	}
	return out, nil
}

// historyChunk is how many pairs one history statement binds.
const historyChunk = 100

// readObservationCands: per pair, per (predicate, source, value type) the latest
// observation by event time among the rows the view admits at the pair's T and
// the reader may read — all Current needs (it ranks by source and keeps only
// declared types), as readCandidates does for "now".
func readObservationCands(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string,
	pairs []histPair, o histOpts, out []histRaw) error {
	b := &sqlb{scope: scope}
	sql := b.pairsCTE(pairs) + `
		SELECT DISTINCT ON (p.ord, o.predicate, COALESCE(e.source_id, ''), o.value_type)
			p.ord, o.id, o.predicate, o.value_type, o.value_date, o.value_number, o.value_text, o.value_entity_id, o.value_decimal::text,
			o.occurred_at, COALESCE(e.source_id, ''), e.classification, e.parties, COALESCE(o.evidence_id, ''), o.classification,
			o.learned_at, o.created_at, COALESCE(o.mapping_revision, 0), o.measurement, COALESCE(o.unit, '')
		FROM p JOIN observations o ON o.namespace_id = ` + b.arg(ns) + ` AND o.entity_id = p.entity
		LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE TRUE` + viewPredicate("o", "p.t", o.View)
	if o.Window != nil {
		sql += " AND o.occurred_at >= " + b.arg(o.Window.From.UTC()) + " AND o.occurred_at < " + b.arg(o.Window.To.UTC())
	}
	sql += b.typedRowVisible("o.evidence_id", "o.classification") + `
		ORDER BY p.ord, o.predicate, COALESCE(e.source_id, ''), o.value_type, o.occurred_at DESC, o.id DESC`
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c Candidate
		var ord, id int64
		var tags, parties, rowTags []string
		var learned *time.Time
		var mrev int32
		var measurement []byte
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append([]any{&ord, &id}, append(v, &c.At, &c.Source, &tags, &parties, &c.EvidenceID, &rowTags,
				&learned, &c.AppliedAt, &mrev, &measurement, &c.Unit)...)
		}); err != nil {
			return err
		}
		if len(measurement) > 0 { // ADR-0161 D4, as readCandidates reads it
			var m domain.MeasurementContext
			if err := json.Unmarshal(measurement, &m); err != nil {
				return fmt.Errorf("objects: measurement of observation %d: %w", id, err)
			}
			c.Measurement = &m
		}
		c.ID = fmt.Sprintf("o%020d", id)
		c.Tags, c.Parties = tags, parties
		if c.Tags != nil && c.Parties == nil {
			c.Parties = []string{}
		}
		if len(rowTags) > 0 {
			c.RowTags = rowTags
		}
		c.AppliedAt = c.AppliedAt.UTC()
		if learned != nil {
			l := learned.UTC()
			c.LearnedAt = &l
		}
		c.MappingRevision = int(mrev)
		out[ord-1].Cands = append(out[ord-1].Cands, c)
	}
	return rows.Err()
}

// readItemCands: per pair, every value of every knowledge item that was a
// resolution winner about the entity at the pair's T (ResolutionAsOf) and that
// the reader may read (its classification). Items are a person's or a
// producer's word, not mapping output: both views read them by system time.
func readItemCands(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry, ns string,
	pairs []histPair, o histOpts, out []histRaw) error {
	b := &sqlb{scope: scope}
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, r.kind, r.actor, ki.id, ki.asserted_by, ki.asserted_at, ki.classification, COALESCE(ki.evidence_id, ''),
			sv.predicate, sv.value_type, sv.value_date, sv.value_number, sv.value_text, sv.value_entity_id, sv.value_decimal::text, r.system_from
		FROM p JOIN resolutions r ON r.namespace_id = ` + b.arg(ns) + ` AND r.entity_id = p.entity AND ` + ResolutionAsOf("r", "p.t") + `
		JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
		JOIN statement_values sv ON sv.item_id = ki.id
		WHERE TRUE`
	if o.Window != nil {
		sql += " AND ki.asserted_at >= " + b.arg(o.Window.From.UTC()) + " AND ki.asserted_at < " + b.arg(o.Window.To.UTC())
	}
	fence, fargs := sqlfence.TextArray("ki.classification").Where(scope, len(b.args))
	b.args = append(b.args, fargs...)
	sql += fence + " ORDER BY p.ord, ki.id, sv.predicate"
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var c Candidate
		var ord int64
		var kind, actor, itemID string
		var tags []string
		var from time.Time
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append(append([]any{&ord, &kind, &actor, &itemID, &c.Source, &c.At, &tags, &c.EvidenceID}, v...), &from)
		}); err != nil {
			return err
		}
		if reg.EntityScoped(kind) && actor != domain.ResolutionActorAll {
			continue
		}
		key := strconv.FormatInt(ord, 10) + "\x00" + itemID + "\x00" + c.Predicate
		if seen[key] {
			continue // one item can win two resolution rows
		}
		seen[key] = true
		c.ID = "i" + itemID
		c.Tags, c.Parties = tags, []string{}
		if c.Tags == nil {
			c.Tags = []string{}
		}
		from = from.UTC()
		c.AppliedAt, c.LearnedAt = from, &from
		out[ord-1].Cands = append(out[ord-1].Cands, c)
	}
	return rows.Err()
}

// readMints reads each pair's entity handle: whether it was minted by T and
// whether the reader may read the mint.
func readMints(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, out []histRaw) error {
	b := &sqlb{scope: scope}
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, en.created_at, en.created_at <= p.t, (TRUE` + b.typedRowVisible("en.first_seen_evidence", "en.first_seen_classification") + `),
			COALESCE(en.first_seen_evidence, '')
		FROM p JOIN entities en ON en.id = p.entity AND en.namespace_id = ` + b.arg(ns)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var h histRaw
		if err := rows.Scan(&ord, &h.CreatedAt, &h.Minted, &h.MintVisible, &h.FirstSeen); err != nil {
			return err
		}
		h.HasHandle, h.CreatedAt = true, h.CreatedAt.UTC()
		r := &out[ord-1]
		r.HasHandle, r.Minted, r.MintVisible, r.CreatedAt, r.FirstSeen = h.HasHandle, h.Minted, h.MintVisible, h.CreatedAt, h.FirstSeen
	}
	return rows.Err()
}

// readLinksAsOf reads each pair's links that were confirmed at T
// (LinkConfirmedAsOf) and that the reader may read (sqlfence.LinkExists),
// newest first, at most getMaxLinks per pair (GetObject's bound).
func readLinksAsOf(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, out []histRaw) error {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	sel := `SELECT p.ord, l.id, l.relation, l.family, l.from_ref, l.to_ref, COALESCE(l.evidence_id, ''), l.asserted_at, l.valid_from, l.valid_to
		FROM p JOIN links l ON l.namespace_id = ` + nsArg + ` AND `
	cond := ` WHERE ` + LinkConfirmedAsOf("l", "p.t") + b.linkVisible("l")
	sql := b.pairsCTE(pairs) + `
		SELECT * FROM (` + sel + `l.from_ref = '` + domain.RefPrefixEntity + `' || p.entity` + cond + `
		UNION ` + sel + `l.to_ref = '` + domain.RefPrefixEntity + `' || p.entity` + cond + `) x
		ORDER BY 1, 8 DESC, 2`
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var l rawLink
		if err := rows.Scan(&ord, &l.LinkID, &l.Relation, &l.Family, &l.From, &l.To, &l.EvidenceID, &l.AssertedAt, &l.ValidFrom, &l.ValidTo); err != nil {
			return err
		}
		if len(out[ord-1].Links) >= getMaxLinks {
			continue
		}
		l.AssertedAt = l.AssertedAt.UTC()
		out[ord-1].Links = append(out[ord-1].Links, l)
	}
	return rows.Err()
}

// typedLink renders a raw link as seen from entityID (GetObject's shape).
func typedLink(kinds *domain.KindRegistry, rels *domain.RelationRegistry, entityID string, raw rawLink) domain.ObjectLink {
	l := raw.ObjectLink
	ref := domain.EntityRef(entityID)
	l.Direction, l.OtherRef, l.Label = domain.ObjectLinkOut, raw.To, l.Relation
	if raw.From != ref {
		l.Direction, l.OtherRef = domain.ObjectLinkIn, raw.From
		if rs, ok := rels.Spec(l.Relation); ok && rs.Inverse != "" {
			l.Label = rs.Inverse
		}
	}
	if id, ok := strings.CutPrefix(l.OtherRef, domain.RefPrefixEntity); ok {
		if k, ok := kinds.ObjectKind(id); ok {
			l.OtherKind = k.Kind
		} else if stem, ok := domain.EntityKindFromID(id); ok {
			l.OtherKind = stem
		}
	}
	return l
}

// overwrittenSince reads the connection dates of the (source, property) pairs
// of kind whose history coverage is `overwritten` (ADR-0161 D7): keyed
// source + "\x00" + property. Coverage is the source's own statement about
// its history, not a row of anyone's data: it carries no fence.
func overwrittenSince(ctx context.Context, tx pgx.Tx, kind string) (map[string]time.Time, error) {
	rows, err := tx.Query(ctx, `SELECT source_id, property, connected_at FROM source_history_coverage
		WHERE kind IN ($1, '') AND coverage = $2 ORDER BY kind`, kind, string(domain.CoverageOverwritten))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var src, prop string
		var at time.Time
		if err := rows.Scan(&src, &prop, &at); err != nil {
			return nil, err
		}
		out[src+"\x00"+prop] = at.UTC() // ordered by kind: the kind's own row ('' sorts first) wins
	}
	return out, rows.Err()
}

// readConfirmationsAsOf reads, per pair, each source's latest confirmation of
// the entity by the pair's T: the learned time of its deliveries the view
// admits at T and the reader may read, and its standing items' resolution
// times — the freshness clock of an as-of answer (ADR-0161 D9), fenced like
// every candidate so a hidden delivery never makes a value look fresh.
func readConfirmationsAsOf(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, view string, out []histRaw) error {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, COALESCE(e.source_id, ''), max(` + learnedExpr("o") + `)
		FROM p JOIN observations o ON o.namespace_id = ` + nsArg + ` AND o.entity_id = p.entity
		LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE TRUE` + viewPredicate("o", "p.t", view) + b.typedRowVisible("o.evidence_id", "o.classification") + `
		GROUP BY 1, 2
		UNION ALL
		SELECT p.ord, ki.asserted_by, max(r.system_from)
		FROM p JOIN resolutions r ON r.namespace_id = ` + nsArg + ` AND r.entity_id = p.entity AND ` + ResolutionAsOf("r", "p.t") + `
		JOIN knowledge_items ki ON ki.id = r.item_id`
	fence, fargs := sqlfence.TextArray("ki.classification").Where(scope, len(b.args))
	b.args = append(b.args, fargs...)
	sql += " WHERE TRUE" + fence + " GROUP BY 1, 2"
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var src string
		var at time.Time
		if err := rows.Scan(&ord, &src, &at); err != nil {
			return err
		}
		r := &out[ord-1]
		if r.Conf == nil {
			r.Conf = map[string]time.Time{}
		}
		if cur, ok := r.Conf[src]; !ok || at.After(cur) {
			r.Conf[src] = at.UTC()
		}
	}
	return rows.Err()
}
