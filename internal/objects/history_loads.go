package objects

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// HistoryLoads answers domain.ObjectHistoryLoads for a resolved predicate
// (ENG-3359; ADR-0192 D2, D4): per source and property of one kind, how many
// observations still in force came in a declared history load
// (evidence.history_load, migration 0095), and their event-time span.
//
// The statement is driven from the sources' evidence rows (the unique
// evidence_source_revision index leads with namespace_id, source_id) to their
// observations (idx_observations_evidence), never from a scan of the kind's
// observations: a catalogue page reads it for each of a kind's sources. Each
// counted row passes the typed-row fence (the reader sees exactly the counts
// it would see if the rows hidden from it did not exist) and the current
// view's retirement rule (a superseded mapping's rows are not in force).
// Observations only: events and knowledge items carry no property values a
// dataset reads under source history coverage.
func (r *Reader) HistoryLoads(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectHistoryLoadQuery) ([]domain.ObjectHistoryLoad, error) {
	if scope == nil {
		return nil, domain.ErrQueryScopeMissing
	}
	if len(q.Sources) > domain.ObjectHistoryLoadMaxSources {
		return nil, invalid("a history-load read names %d sources; at most %d", len(q.Sources), domain.ObjectHistoryLoadMaxSources)
	}
	ns := orDefault(q.Namespace)
	spec, ok := r.kinds.KindsFor(ns).Spec(q.Kind)
	if !ok {
		return nil, invalid("kind %q is not declared", q.Kind)
	}
	prefix := spec.ObjectPrefix()
	if prefix == "" || len(q.Sources) == 0 {
		return nil, nil
	}
	sql, args := historyLoadsSQL(scope, ns, prefix, q.Sources)
	var out []domain.ObjectHistoryLoad
	err := r.read(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h domain.ObjectHistoryLoad
			var n int64
			if err := rows.Scan(&h.Source, &h.Property, &n, &h.First, &h.Last); err != nil {
				return err
			}
			h.Values, h.First, h.Last = int(n), h.First.UTC(), h.Last.UTC()
			out = append(out, h)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Property < out[j].Property
	})
	return out, nil
}

// historyLoadsSQL is HistoryLoads's statement and its arguments. The kind's
// objects are the entity ids "<prefix>/…" (domain.EntityKindFromID); the
// prefix is matched with left() rather than LIKE so no character of it is a
// pattern.
func historyLoadsSQL(scope *domain.TagPredicate, ns, prefix string, sources []string) (string, []any) {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	srcArg := b.arg(sources)
	stem := prefix + "/"
	stemArg := b.arg(stem)
	lenArg := b.arg(len([]rune(stem)))
	sql := `SELECT e.source_id, o.predicate, count(*), min(o.occurred_at), max(o.occurred_at)
		FROM evidence e
		JOIN observations o ON o.evidence_id = e.id
		WHERE e.namespace_id = ` + nsArg + ` AND e.source_id = ANY(` + srcArg + `::text[]) AND e.history_load
		  AND o.namespace_id = ` + nsArg + ` AND left(o.entity_id, ` + lenArg + `::int) = ` + stemArg + `::text` +
		b.typedRowVisible("o.evidence_id", "o.classification") + NotRetired("o") + `
		GROUP BY e.source_id, o.predicate`
	return sql, b.args
}
