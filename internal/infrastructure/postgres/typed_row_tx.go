package postgres

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// InTypedRowTx runs fn in one transaction over the typed-row writes and the
// caller's own statements (domain.TypedRowTransactor, ADR-0161 D5): a repair
// promotion writes the new revision's rows, reinstates and retires, and records
// its registry rows, all committing together or not at all (review F8).
//
// The object rows the transaction's observations touch are recomputed once
// each, after fn and before the commit (flushObjects), not once per
// observation: one record is one transaction carrying one observation per
// mapped output, and recomputing its object row after each of them left a
// dead row version per output until a vacuum (ENG-2461). The history rows and
// the object row still commit together (ADR-0149 D3).
func (s *PgEventStore) InTypedRowTx(ctx context.Context, fn func(ctx context.Context, tx domain.TypedRowTx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		t := &pgTypedRowTx{s: s, tx: tx}
		if err := fn(ctx, t); err != nil {
			return err
		}
		return t.flushObjects(ctx)
	})
}

// pgTypedRowTx is one open typed-row transaction. Each writer method runs in
// a savepoint (pgx nested transaction), so an error from one write — a
// refusal the caller counts and moves past, or a failed statement — undoes
// that write alone and leaves the transaction usable, exactly as a failed
// standalone EventStore call leaves the database.
type pgTypedRowTx struct {
	s  *PgEventStore
	tx pgx.Tx
	// pending are the entities whose observations this transaction inserted
	// and whose object rows flushObjects has not recomputed yet.
	pending objectRowsPending
	// emitted are the objects this transaction already wrote an ontology
	// change event for (ADR-0168 D1: one per object per write).
	emitted emittedSet
}

// emitting runs fn (a savepoint's writes) with a scratch copy of the
// emitted set and keeps the copy only when fn succeeded: a rolled-back
// savepoint's events are gone, so its entries must go too.
func (t *pgTypedRowTx) emitting(fn func(seen emittedSet) error) error {
	scratch := make(emittedSet, len(t.emitted))
	for k, v := range t.emitted {
		scratch[k] = v
	}
	if err := fn(scratch); err != nil {
		return err
	}
	t.emitted = scratch
	return nil
}

// objectRowsPending is a set of (namespace, entity) whose object row is
// recomputed later in the same transaction.
type objectRowsPending map[string]map[string]bool

func (p *objectRowsPending) add(ns, entity string) {
	if *p == nil {
		*p = objectRowsPending{}
	}
	if (*p)[ns] == nil {
		(*p)[ns] = map[string]bool{}
	}
	(*p)[ns][entity] = true
}

// flushObjects recomputes every pending object row, in sorted (namespace,
// entity) order. Each entity's lock was taken by its observation's insert
// (objects.LockedInsertCTE) in a savepoint this transaction released, so it is
// still held and the declarations are consulted under it, exactly as the
// immediate recompute did. A row a later write in the transaction already
// recomputed (a retirement, a mint, a chunk merge) is unchanged and the
// upsert writes nothing.
func (t *pgTypedRowTx) flushObjects(ctx context.Context) error {
	nss := make([]string, 0, len(t.pending))
	for ns := range t.pending {
		nss = append(nss, ns)
	}
	sort.Strings(nss)
	for _, ns := range nss {
		ids := make([]string, 0, len(t.pending[ns]))
		for e := range t.pending[ns] {
			ids = append(ids, e)
		}
		sort.Strings(ids)
		for _, e := range ids {
			if err := objects.ApplyLockedStateTx(ctx, t.tx, t.s.kinds, ns, e); err != nil {
				return err
			}
		}
	}
	t.pending = nil
	return nil
}

var _ domain.TypedRowTx = (*pgTypedRowTx)(nil)

func (t *pgTypedRowTx) savepoint(ctx context.Context, fn func(sp pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, t.tx, fn)
}

func (t *pgTypedRowTx) RecordEvent(ctx context.Context, ev domain.Event) (id domain.EventID, inserted bool, err error) {
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		id, inserted, err = t.s.recordEventTx(ctx, sp, ev)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return id, inserted, nil
}

func (t *pgTypedRowTx) RecordObservation(ctx context.Context, ob domain.Observation) (inserted bool, err error) {
	// The savepoint's own set: an entity joins the transaction's pending set
	// only once its insert is released into the transaction.
	var touched objectRowsPending
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		inserted, err = t.s.recordObservationTx(ctx, sp, ob, &touched)
		return err
	})
	if err != nil {
		return false, err
	}
	for ns, ids := range touched {
		for e := range ids {
			t.pending.add(ns, e)
		}
	}
	return inserted, nil
}

func (t *pgTypedRowTx) RetireRows(ctx context.Context, namespace string, sourceRefs []string, reason, retiredBy string) (n int, err error) {
	err = t.emitting(func(seen emittedSet) error {
		return t.savepoint(ctx, func(sp pgx.Tx) error {
			n, err = t.s.retireRowsTx(ctx, sp, namespace, sourceRefs, reason, retiredBy, seen)
			return err
		})
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (t *pgTypedRowTx) ReinstateRows(ctx context.Context, namespace string, sourceRefs []string) (n int, err error) {
	err = t.emitting(func(seen emittedSet) error {
		return t.savepoint(ctx, func(sp pgx.Tx) error {
			n, err = t.s.reinstateRowsTx(ctx, sp, namespace, sourceRefs, seen)
			return err
		})
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Exec runs one of the caller's own statements in the transaction.
func (t *pgTypedRowTx) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := t.tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("typed-row tx exec: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Query runs one of the caller's own queries in the transaction, calling row
// per result row.
func (t *pgTypedRowTx) Query(ctx context.Context, sql string, args []any, row func(scan func(dest ...any) error) error) error {
	rows, err := t.tx.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("typed-row tx query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("typed-row tx query: %w", err)
	}
	return nil
}
