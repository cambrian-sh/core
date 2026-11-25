package objects

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// Rebuild jobs on the read side (ENG-1114, migration 0094). An ontology change
// that makes an object table stale no longer rebuilds it before it returns:
// the table keeps serving while a background walk recomputes its rows in
// place (state.go Rebuild, one job per table). A current read whose answer
// depends on what the walk has not recomputed yet is refused with
// domain.ErrObjectsRebuilding instead of answered from stale rows:
//
//   - ListObjects, when the request touches a changed property — a field
//     (every declared property when it names none), a condition, a sort key,
//     a group key, a metric, a link filter's condition — of the root table or
//     a link filter's target table, or when the change touched everything
//     (AllProperties: a new table, a row-format bump, a kind-level change);
//   - GetObject, for an object the walk has not reached.
//
// Writes keep maintaining every row they touch under the new declarations
// meanwhile. As-of reads read history, never the tables, and are not
// affected.

// RebuildState is one table's pending rebuild.
type RebuildState struct {
	Table string
	// Changed are the properties the walk may still change; AllProperties
	// for all of them and the rows' existence.
	Changed []string
	// CursorNS, CursorEntity: the last object the walk committed (byte
	// order); empty before its first batch.
	CursorNS, CursorEntity string
	Done, Total            int64
	TargetHash             string
	LastError              string
}

// Covers reports whether prop's stored values may still change.
func (s RebuildState) Covers(prop string) bool {
	return slices.Contains(s.Changed, AllProperties) || slices.Contains(s.Changed, prop)
}

// Walked reports whether the walk has recomputed (ns, entity) already.
func (s RebuildState) Walked(ns, entity string) bool {
	if s.CursorNS == "" && s.CursorEntity == "" {
		return false
	}
	return !rebuildKey{ns, entity}.after(s.CursorNS, s.CursorEntity)
}

// Err is the refusal of a read that depends on this rebuild.
func (s RebuildState) Err() error {
	return fmt.Errorf("%w: %s is rebuilding, %d of %d objects done; retry when it finishes",
		domain.ErrObjectsRebuilding, s.Table, s.Done, s.Total)
}

const rebuildCols = `table_name, target_hash, changed_properties, cursor_ns, cursor_entity, done, total, last_error`

func scanRebuilds(rows pgx.Rows) ([]RebuildState, error) {
	defer rows.Close()
	var out []RebuildState
	for rows.Next() {
		var s RebuildState
		if err := rows.Scan(&s.Table, &s.TargetHash, &s.Changed, &s.CursorNS, &s.CursorEntity, &s.Done, &s.Total, &s.LastError); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// PendingRebuilds lists every table's pending rebuild, by table name.
func PendingRebuilds(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) ([]RebuildState, error) {
	rows, err := q.Query(ctx, `SELECT `+rebuildCols+` FROM object_table_rebuilds ORDER BY table_name`)
	if err != nil {
		return nil, err
	}
	return scanRebuilds(rows)
}

// rebuildsOf reads the pending rebuilds of tables, in the read's own snapshot.
func rebuildsOf(ctx context.Context, tx pgx.Tx, tables []string) (map[string]RebuildState, error) {
	rows, err := tx.Query(ctx, `SELECT `+rebuildCols+` FROM object_table_rebuilds WHERE table_name = ANY($1)`, tables)
	if err != nil {
		return nil, err
	}
	states, err := scanRebuilds(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]RebuildState, len(states))
	for _, s := range states {
		out[s.Table] = s
	}
	return out, nil
}

// listRebuildCheck refuses a current list that touches what a pending rebuild
// may still change (see the file comment).
func listRebuildCheck(ctx context.Context, tx pgx.Tx, c checked) error {
	root := TableName(c.Spec.Kind)
	tables := []string{root}
	for _, l := range c.Links {
		for _, h := range l.Hops {
			tables = append(tables, TableName(h.ToKind.Kind))
		}
	}
	jobs, err := rebuildsOf(ctx, tx, tables)
	if err != nil || len(jobs) == 0 {
		return err
	}
	if s, ok := jobs[root]; ok {
		if slices.Contains(s.Changed, AllProperties) {
			return s.Err()
		}
		for _, p := range listUsedProps(c) {
			if s.Covers(p) {
				return s.Err()
			}
		}
	}
	for _, l := range c.Links {
		for i, h := range l.Hops {
			s, ok := jobs[TableName(h.ToKind.Kind)]
			if !ok {
				continue
			}
			if slices.Contains(s.Changed, AllProperties) || (i == len(l.Hops)-1 && s.Covers(l.Cond.Prop.Name)) {
				return s.Err()
			}
		}
	}
	return nil
}

// listUsedProps names every root property a current list reads: its fields
// (all declared properties when it names none and is not a group request),
// conditions, sort keys, group keys and metrics.
func listUsedProps(c checked) []string {
	var out []string
	if len(c.Fields) == 0 && !c.Group {
		for _, p := range c.Props {
			out = append(out, p.Name)
		}
	}
	for _, p := range c.Fields {
		out = append(out, p.Name)
	}
	for _, w := range c.Where {
		out = append(out, w.Prop.Name)
	}
	for _, s := range c.OrderBy {
		out = append(out, s.Prop.Name)
	}
	for _, g := range c.GroupBy {
		out = append(out, g.Name)
	}
	for _, m := range c.Metrics {
		if m.Prop != nil {
			out = append(out, m.Prop.Name)
		}
	}
	return out
}

// getRebuildCheck refuses GetObject of an object a pending rebuild of its
// table has not reached yet.
func getRebuildCheck(ctx context.Context, tx pgx.Tx, kind, ns, entityID string) error {
	jobs, err := rebuildsOf(ctx, tx, []string{TableName(kind)})
	if err != nil {
		return err
	}
	if s, ok := jobs[TableName(kind)]; ok && !s.Walked(ns, entityID) {
		return s.Err()
	}
	return nil
}
