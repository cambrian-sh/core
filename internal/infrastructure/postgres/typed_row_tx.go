package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// InTypedRowTx runs fn in one transaction over the typed-row writes and the
// caller's own statements (domain.TypedRowTransactor, ADR-0161 D5): a repair
// promotion writes the new revision's rows, reinstates and retires, and records
// its registry rows, all committing together or not at all (review F8).
func (s *PgEventStore) InTypedRowTx(ctx context.Context, fn func(ctx context.Context, tx domain.TypedRowTx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(ctx, &pgTypedRowTx{s: s, tx: tx})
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
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		inserted, err = t.s.recordObservationTx(ctx, sp, ob)
		return err
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

func (t *pgTypedRowTx) RetireRows(ctx context.Context, namespace string, sourceRefs []string, reason, retiredBy string) (n int, err error) {
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		n, err = t.s.retireRowsTx(ctx, sp, namespace, sourceRefs, reason, retiredBy)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (t *pgTypedRowTx) ReinstateRows(ctx context.Context, namespace string, sourceRefs []string) (n int, err error) {
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		n, err = t.s.reinstateRowsTx(ctx, sp, namespace, sourceRefs)
		return err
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
