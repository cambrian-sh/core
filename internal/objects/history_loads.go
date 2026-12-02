package objects

import (
	"context"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// HistoryLoads answers domain.ObjectHistoryLoads for a resolved predicate
// (ENG-3359, ENG-3367; ADR-0192 D2, D4): per source and property of one kind,
// how many observations are in force, how many of them came in a declared
// history load (evidence.history_load, migration 0095), and those values'
// event-time span. With no sources named it lists every source that holds
// values of the kind: a catalogue that listed only the declared sources and
// the sources on a few example objects hid the source holding most of a
// kind's history (live run w27e1).
//
// The statement reads the kind's observations (entity ids under its id
// prefix) in the namespace, grouped by the row's own logical_source. Each
// counted row passes the typed-row fence (the reader sees exactly the counts
// it would see if the rows hidden from it did not exist) and the current
// view's retirement rule (a superseded mapping's rows are not in force). It
// runs under the reader's statement timeout; a caller treats a refusal as
// "not read". Observations only: events and knowledge items carry no
// property values a dataset reads under source history coverage.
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
	if prefix == "" {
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
			var total, hist int64
			var first, last *time.Time
			if err := rows.Scan(&h.Source, &h.Property, &total, &hist, &first, &last); err != nil {
				return err
			}
			h.Total, h.Values = int(total), int(hist)
			if first != nil && last != nil {
				h.First, h.Last = first.UTC(), last.UTC()
			}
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
// pattern. A row with no logical source (no evidence) belongs to no source
// and is left out. sources empty = every source.
func historyLoadsSQL(scope *domain.TagPredicate, ns, prefix string, sources []string) (string, []any) {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	stem := prefix + "/"
	stemArg := b.arg(stem)
	lenArg := b.arg(len([]rune(stem)))
	where := `o.namespace_id = ` + nsArg + ` AND left(o.entity_id, ` + lenArg + `::int) = ` + stemArg + `::text AND ` + rowSource("o") + ` <> ''`
	if len(sources) > 0 {
		where += ` AND ` + rowSource("o") + ` = ANY(` + b.arg(sources) + `::text[])`
	}
	hist := `COALESCE(e.history_load, FALSE)`
	sql := `SELECT ` + rowSource("o") + `, o.predicate, count(*), count(*) FILTER (WHERE ` + hist + `),
			min(o.occurred_at) FILTER (WHERE ` + hist + `), max(o.occurred_at) FILTER (WHERE ` + hist + `)
		FROM observations o
		LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE ` + where + b.typedRowVisible("o.evidence_id", "o.classification") + NotRetired("o") + `
		GROUP BY 1, 2`
	return sql, b.args
}
