package objects_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/internal/objects"
)

// The pipelined recompute of the chunk merge (ApplyLockedStatesTx, ENG-2462)
// against the entity-by-entity one (ApplyLockedStateTx) over the same history:
// after history changed underneath the object rows — an entity whose history
// is gone (its row is deleted), an entity whose value changed, an entity whose
// row is missing — both leave byte-identical object rows, vis_classes included.
func TestPg_ApplyLockedStatesTxEqualsEntityByEntity(t *testing.T) {
	const ns = "bulkapply"
	e := newEnv(t, ns, []string{bulkKind}, bulkOrder())
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE namespace_id = $1)`, ns)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM events WHERE namespace_id = $1`, ns)
	})
	const n = 12
	for i := 0; i < n; i++ {
		id := string(fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)))
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties)
			VALUES (evidence_id_key($1),$2,'erp',$1,'sha256:test',$3,$4)`, id, ns, []string{"ops", fmt.Sprintf("site%d", i%3)}, []string{fmt.Sprintf("p%d", i%2)}); err != nil {
			t.Fatal(err)
		}
	}
	for i, r := range bulkRows(ns, n) {
		var err error
		if r.Event != nil {
			_, _, err = e.events.RecordEvent(e.ctx, *r.Event)
		} else {
			_, err = e.events.RecordObservation(e.ctx, *r.Observation)
		}
		if err != nil && !strings.Contains(err.Error(), "refused") {
			t.Fatalf("row %d: %v", i, err)
		}
	}
	entities := make([]string, n)
	for i := range entities {
		entities[i] = fmt.Sprintf("%s/O-%d", bulkKind, i)
	}
	table := objects.TableName(bulkKind)
	// History changes the maintainer has not seen yet.
	for _, q := range []string{
		`DELETE FROM observations WHERE namespace_id = $1 AND entity_id = 'bulkord/O-0'`,
		`UPDATE observations SET value_text = 'lost' WHERE namespace_id = $1 AND entity_id = 'bulkord/O-2' AND predicate = 'status'`,
		`DELETE FROM ` + table + ` WHERE namespace_id = $1 AND entity_id = 'bulkord/O-3'`,
	} {
		if _, err := e.pool.Exec(e.ctx, q, ns); err != nil {
			t.Fatal(err)
		}
	}
	recompute := func(apply func(ctx context.Context, tx pgx.Tx) error) string {
		t.Helper()
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(e.ctx)) }() // each side starts from the same history
		if err := objects.LockEntitiesTx(e.ctx, tx, ns, entities); err != nil {
			t.Fatal(err)
		}
		if err := apply(e.ctx, tx); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(e.ctx, `SELECT (to_jsonb(t) - 'updated_at')::text FROM `+table+` t WHERE namespace_id = $1 ORDER BY entity_id`, ns)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	one := recompute(func(ctx context.Context, tx pgx.Tx) error {
		for _, id := range entities {
			if err := objects.ApplyLockedStateTx(ctx, tx, e.onto, ns, id); err != nil {
				return err
			}
		}
		return nil
	})
	batched := recompute(func(ctx context.Context, tx pgx.Tx) error {
		return objects.ApplyLockedStatesTx(ctx, tx, e.onto, ns, entities)
	})
	if one != batched {
		t.Fatalf("pipelined recompute differs from entity by entity:\none by one:\n%.2000s\npipelined:\n%.2000s", one, batched)
	}
	if strings.Contains(batched, `"bulkord/O-0"`) {
		t.Error("an entity with no history left kept its object row")
	}
	if !strings.Contains(batched, `"bulkord/O-3"`) || !strings.Contains(batched, `"lost"`) {
		t.Errorf("the recompute did not restore the missing row or pick up the changed value:\n%.2000s", batched)
	}
	if strings.Count(batched, "\n")+1 != n-1 {
		t.Errorf("object rows = %d, want %d", strings.Count(batched, "\n")+1, n-1)
	}
}
