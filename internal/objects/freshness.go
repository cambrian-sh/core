package objects

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// Freshness at evaluation time (ADR-0161 D9, revision 3a). A property that
// declares `freshness` (a maximum age) has its winning value judged at an
// evaluation time T — now for a current read, the as-of time for an as-of
// read: its age is T minus the latest time ≤ T at which the winning SOURCE
// confirmed the object (the source's last delivery about it, by learned_at),
// not the value's event time — an order status unchanged for months is still
// current while the source keeps confirming it. Over the limit the value is
// stale: shown with its flag and age in GetObject (and fresher values of other
// sources as alternatives), and treated as absent by filters, sort, groups,
// metrics and list rows unless the request sets IncludeStale. The verdict
// depends only on T, never on the day the read runs.
//
// A source whose confirmation time is unknown (pre-migration rows without
// learned_at count their applied time, D11) is judged by what history has; a
// winner with no confirmation at all is stale (fail-closed: no claim of
// freshness without evidence of it).

// freshnessOf is the property's declared maximum age; false when it declares
// none (or an unparsable one, which NewKindRegistry refuses).
func freshnessOf(vs domain.ValueSpec) (time.Duration, bool) {
	if vs.Freshness == "" {
		return 0, false
	}
	d, err := time.ParseDuration(vs.Freshness)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// hasFreshness reports whether any property of spec declares freshness.
func hasFreshness(spec domain.KindSpec) bool {
	for _, vs := range spec.Predicates {
		if _, ok := freshnessOf(vs); ok {
			return true
		}
	}
	return false
}

// ApplyConfirmations records, on every declared property that declares
// freshness, the winning source's latest confirmation from conf (source →
// time). Pure.
func ApplyConfirmations(spec domain.KindSpec, st *State, conf map[string]time.Time) {
	for name, p := range st.Props {
		if _, ok := freshnessOf(spec.Predicates[name]); !ok {
			continue
		}
		if at, ok := conf[p.Source]; ok {
			t := at.UTC()
			p.Confirmed = &t
		} else {
			p.Confirmed = nil
		}
		st.Props[name] = p
	}
}

// Freshen judges every property that declares freshness at evaluation time
// at: Age = at − Confirmed, Stale when Age exceeds the limit or nothing
// confirmed the winner. Pure; the same at always gives the same verdict.
func Freshen(spec domain.KindSpec, st *State, at time.Time) {
	for name, p := range st.Props {
		limit, ok := freshnessOf(spec.Predicates[name])
		if !ok {
			continue
		}
		p.Stale, p.Age = staleAt(limit, p.Confirmed, at)
		st.Props[name] = p
	}
}

// staleAt is the D9 verdict for one value.
func staleAt(limit time.Duration, confirmed *time.Time, at time.Time) (bool, time.Duration) {
	if confirmed == nil {
		return true, 0
	}
	age := at.Sub(*confirmed)
	if age < 0 {
		age = 0
	}
	return age > limit, age
}

// readConfirmations reads, per source, the latest time it confirmed entity:
// its observations' learned_at (applied time where unknown) and its knowledge
// items' resolution times. The current read's clock (the maintainer stores the
// winner's in the row): every delivery counts, retired or not — a retirement
// says a value no longer counts, not that the source did not deliver.
func readConfirmations(ctx context.Context, tx pgx.Tx, ns, entity string) (map[string]time.Time, error) {
	rows, err := tx.Query(ctx, confirmationsSQL, ns, entity)
	if err != nil {
		return nil, err
	}
	return scanConfirmations(rows)
}

// confirmationsSQL is readConfirmations' read ($1 namespace, $2 entity); the
// batched recompute (ApplyLockedStatesTx) queues the same statement.
var confirmationsSQL = `
		SELECT COALESCE(e.source_id, ''), max(` + learnedExpr("o") + `)
		FROM observations o LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE o.namespace_id = $1 AND o.entity_id = $2
		GROUP BY 1
		UNION ALL
		SELECT ki.asserted_by, max(r.system_from)
		FROM resolutions r JOIN knowledge_items ki ON ki.id = r.item_id
		WHERE r.namespace_id = $1 AND r.entity_id = $2
		GROUP BY 1`

// scanConfirmations reads confirmationsSQL's rows and closes them.
func scanConfirmations(rows pgx.Rows) (map[string]time.Time, error) {
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var src string
		var at time.Time
		if err := rows.Scan(&src, &at); err != nil {
			return nil, err
		}
		if cur, ok := out[src]; !ok || at.After(cur) {
			out[src] = at.UTC()
		}
	}
	return out, rows.Err()
}
