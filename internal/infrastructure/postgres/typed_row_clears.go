package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// stagedObs is one observation of a chunk merge, as the clear admission
// (admitClears) needs it: arrival position, value identity and whether it is
// a typed absence (ADR-0161 D5).
type stagedObs struct {
	row        int // index into the chunk's rows
	ns         string
	entity     string
	predicate  string
	evidence   string // "ev_<uuid>" or ""
	occurredAt time.Time
	sourceRef  string
	clear      bool
}

// clearGroup is the scope a clear is judged in: one source's rows of one
// property of one entity.
type clearGroup struct{ ns, entity, predicate, source string }

// rowRank orders rows within a group as Current does within a source: event
// time, then id. Staged rows have no id yet; every stored row's id is smaller
// than theirs, and they get ids in arrival order, so seq = -1 for the stored
// latest and the arrival index for a staged row ranks them exactly.
type rowRank struct {
	at      time.Time
	seq     int
	cleared bool
}

func (a rowRank) after(b rowRank) bool {
	if !a.at.Equal(b.at) {
		return a.at.After(b.at)
	}
	return a.seq > b.seq
}

// admitClears decides, for a chunk merge, which clears land (ADR-0161 D5,
// typed absence): exactly the ones the per-row path admits when the rows
// arrive in chunk order — a clear lands when its source's latest current row
// of the property (stored, or staged before it in the chunk) is a value. A
// chunk holds all revisions of its entities (entity-disjoint chunks), so a
// set, clear, clear of one property in one chunk writes the first clear only.
// Runs after the chunk's entity locks, so no other writer moves the stored
// rows it reads. Returns, per staged clear's row index, skipped (nothing to
// clear: no row is written and none is stored — not an output) or a duplicate
// of a stored or earlier staged clear (already stored, as a conflict reports).
func admitClears(ctx context.Context, tx pgx.Tx, staged []stagedObs) (skipped map[int]bool, err error) {
	clearKeys := map[[3]string]bool{}
	for _, o := range staged {
		if o.clear {
			clearKeys[[3]string{o.ns, o.entity, o.predicate}] = true
		}
	}
	if len(clearKeys) == 0 {
		return nil, nil
	}
	// The sources of the staged rows that share a clear's property.
	evSet := map[string]bool{}
	for _, o := range staged {
		if clearKeys[[3]string{o.ns, o.entity, o.predicate}] && o.evidence != "" {
			evSet[o.evidence] = true
		}
	}
	source := map[string]string{}
	if len(evSet) > 0 {
		var keys []string
		for id := range evSet {
			k, err := optionalEvidenceKey(domain.EvidenceID(id))
			if err != nil {
				return nil, err
			}
			if k != nil {
				keys = append(keys, *k)
			}
		}
		rows, err := tx.Query(ctx, `SELECT 'ev_' || id::text, source_id FROM evidence WHERE id = ANY($1::uuid[])`, keys)
		if err != nil {
			return nil, fmt.Errorf("bulk merge: clear sources: %w", err)
		}
		for rows.Next() {
			var id, src string
			if err := rows.Scan(&id, &src); err != nil {
				rows.Close()
				return nil, err
			}
			source[id] = src
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	groupOf := func(o stagedObs) clearGroup {
		return clearGroup{o.ns, o.entity, o.predicate, source[o.evidence]}
	}

	// Each group's stored latest current row.
	latest := map[clearGroup]*rowRank{}
	var gs []clearGroup
	for _, o := range staged {
		if !o.clear {
			continue
		}
		if g := groupOf(o); !hasGroup(latest, g) {
			latest[g] = nil
			gs = append(gs, g)
		}
	}
	nss, ents, preds, srcs := make([]string, len(gs)), make([]string, len(gs)), make([]string, len(gs)), make([]string, len(gs))
	for i, g := range gs {
		nss[i], ents[i], preds[i], srcs[i] = g.ns, g.entity, g.predicate, g.source
	}
	rows, err := tx.Query(ctx, `
		SELECT g.ord, x.value_type, x.occurred_at
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[]) WITH ORDINALITY AS g(ns, entity, pred, src, ord)
		CROSS JOIN LATERAL (SELECT lo.value_type, lo.occurred_at FROM observations lo
			LEFT JOIN evidence le ON le.id = lo.evidence_id
			WHERE lo.namespace_id = g.ns AND lo.entity_id = g.entity AND lo.predicate = g.pred
			  AND COALESCE(le.source_id, '') = g.src`+objects.NotRetired("lo")+`
			ORDER BY `+objects.LatestRowOrder("lo")+` LIMIT 1) x`, nss, ents, preds, srcs)
	if err != nil {
		return nil, fmt.Errorf("bulk merge: clear admission: %w", err)
	}
	for rows.Next() {
		var ord int64
		var vt string
		var at time.Time
		if err := rows.Scan(&ord, &vt, &at); err != nil {
			rows.Close()
			return nil, err
		}
		latest[gs[ord-1]] = &rowRank{at: at.UTC(), seq: -1, cleared: vt == domain.ValueTypeCleared}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The staged clears whose identity is already stored: a retry, reported
	// as already stored (inserted false, not skipped), as a conflict is.
	stored, err := storedIdentities(ctx, tx, staged)
	if err != nil {
		return nil, err
	}

	// Replay the chunk in arrival order, as row by row.
	skipped = map[int]bool{}
	admitted := map[obsKey]bool{}
	for seq, o := range staged {
		g := groupOf(o)
		if _, tracked := latest[g]; !tracked {
			continue
		}
		r := rowRank{at: o.occurredAt.UTC(), seq: seq, cleared: o.clear}
		if !o.clear {
			if l := latest[g]; l == nil || r.after(*l) {
				latest[g] = &r
			}
			continue
		}
		k := obsKey{o.ns, o.sourceRef, o.occurredAt.UTC()}
		if o.sourceRef != "" && (stored[o.row] || admitted[k]) {
			continue // already stored: the insert's conflict reports it
		}
		if l := latest[g]; l == nil || l.cleared {
			skipped[o.row] = true
			continue
		}
		if o.sourceRef != "" {
			admitted[k] = true
		}
		if l := latest[g]; r.after(*l) {
			latest[g] = &r
		}
	}
	return skipped, nil
}

func hasGroup(m map[clearGroup]*rowRank, g clearGroup) bool {
	_, ok := m[g]
	return ok
}

// storedIdentities reports which staged clears' value identity (namespace,
// identity parts, event time) is already stored.
func storedIdentities(ctx context.Context, tx pgx.Tx, staged []stagedObs) (map[int]bool, error) {
	var rowsAt []int
	var nss, bases, texts []string
	var revs []int32
	var keys [][]byte
	var ats []time.Time
	for _, o := range staged {
		if !o.clear || o.sourceRef == "" {
			continue
		}
		a := identityArgsOf(o.sourceRef)
		rowsAt = append(rowsAt, o.row)
		nss, bases, revs, keys, texts = append(nss, o.ns), append(bases, a.base), append(revs, a.revKey()), append(keys, a.keyKey()), append(texts, a.textKey())
		ats = append(ats, o.occurredAt.UTC())
	}
	out := map[int]bool{}
	if len(rowsAt) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT i.ord FROM unnest($1::text[], $2::text[], $3::int[], $4::bytea[], $5::text[], $6::timestamptz[])
			WITH ORDINALITY AS i(ns, base, rev, key, txt, at, ord)
		WHERE EXISTS (SELECT 1 FROM observations o WHERE o.namespace_id = i.ns AND o.base_ref <> '' AND o.base_ref = i.base
			AND `+objects.IdentityRevision("o")+` = i.rev AND `+objects.IdentityKey("o")+` = i.key
			AND `+objects.IdentityRevisionText("o")+` = i.txt AND o.occurred_at = i.at)`, nss, bases, revs, keys, texts, ats)
	if err != nil {
		return nil, fmt.Errorf("bulk merge: stored clears: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		if err := rows.Scan(&ord); err != nil {
			return nil, err
		}
		out[rowsAt[ord-1]] = true
	}
	return out, rows.Err()
}
