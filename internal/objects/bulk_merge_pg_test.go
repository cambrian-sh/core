package objects_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// The chunk merge (ADR-0162 D2, M1-T22) against the row-by-row writes, over
// the real stores and the live ontology: the same rows written one at a time
// into one namespace and merged as a chunk into another leave identical
// history, roles and object rows; a repeated chunk inserts nothing; the
// declarations' refusals are reported per row by CheckTypedRows.

const bulkKind = "bulkord"

func bulkOrder() domain.KindSpec {
	return domain.KindSpec{Kind: bulkKind, Table: true, Predicates: map[string]domain.ValueSpec{
		"status": {Type: "text"},
		"total":  {Type: "number", Indexed: true},
		"price":  {Type: "decimal"},
	}}
}

// bulkRows is a history of n orders: several revisions per order (one a late
// arrival with an earlier event time), a shipment event with roles per order,
// a duplicate of one identity inside the chunk, and one row the strict kind
// refuses (an undeclared predicate).
func bulkRows(ns string, n int) []domain.TypedRow {
	t0 := time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC)
	ev := func(i int) domain.EvidenceID { return fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)) }
	var rows []domain.TypedRow
	obs := func(i, rev int, pred string, v domain.StatementValue, at time.Duration) {
		entity := fmt.Sprintf("%s/O-%d", bulkKind, i)
		ref := fmt.Sprintf("erp:SO-%d:%s:%s", i, entity, pred)
		src := fmt.Sprintf("r%d", rev)
		v.Predicate = pred
		rows = append(rows, domain.TypedRow{Observation: &domain.Observation{
			NamespaceID: ns, EntityID: entity, Predicate: pred, Value: v,
			OccurredAt: t0.Add(at), Confidence: 1, EvidenceID: ev(i),
			SourceRef: ref + "@r1#" + src, TimeBasis: domain.TimeBasisEvent,
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: 1, SourceRevision: src},
		}})
	}
	for i := 0; i < n; i++ {
		obs(i, 1, "status", txt("open"), time.Duration(i)*time.Minute)
		obs(i, 1, "total", num(float64(10*i)), time.Duration(i)*time.Minute)
		// The measurement context column (ADR-0161 D4) travels too.
		rows[len(rows)-1].Observation.Measurement = &domain.MeasurementContext{Instrument: "scale-7", Method: "weigh", N: 3, Spread: 0.2}
		// An exact decimal (ADR-0161 D2, value_decimal NUMERIC) travels too.
		obs(i, 1, "price", domain.StatementValue{Type: "decimal", Decimal: fmt.Sprintf("%d.10", 100+i)}, time.Duration(i)*time.Minute)
		obs(i, 2, "status", txt("shipped"), time.Duration(i)*time.Minute+2*time.Hour)
		obs(i, 3, "status", txt("picking"), time.Duration(i)*time.Minute+time.Hour) // late, earlier event
		rows = append(rows, domain.TypedRow{Event: &domain.Event{
			NamespaceID: ns, Type: "shipment_created", OccurredAt: time.Date(2026, 2, 1, 10, i%60, 0, 0, time.UTC),
			EvidenceID: ev(i), SourceRef: fmt.Sprintf("erp:SO-%d@r1#r2", i), TimeBasis: domain.TimeBasisEvent,
			Roles:          []domain.EventRole{{Role: "order", EntityID: fmt.Sprintf("%s/O-%d", bulkKind, i)}, {Role: "carrier", EntityID: "carrier/DHL"}},
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: 1, SourceRevision: "r2"},
		}})
	}
	// The same identity twice in one chunk: the first wins, as row by row.
	dup := *rows[0].Observation
	dup.Value = txt("duplicate-must-lose")
	dup.Value.Predicate = "status"
	rows = append(rows, domain.TypedRow{Observation: &dup})
	// Refused by the strict kind: an undeclared predicate.
	bad := *rows[1].Observation
	bad.Predicate, bad.SourceRef = "colour", "erp:SO-0:bulkord/O-0:colour@r1#r1"
	bad.Value = txt("red")
	bad.Value.Predicate = "colour"
	rows = append(rows, domain.TypedRow{Observation: &bad})
	return rows
}

func TestPg_BulkMergeEqualsRowByRow(t *testing.T) {
	const nsA, nsB = "bulkdiffa", "bulkdiffb"
	e := newEnv(t, nsA, []string{bulkKind}, bulkOrder())
	cleanEvents := func() {
		for _, ns := range []string{nsA, nsB} {
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE namespace_id = $1)`, ns)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM events WHERE namespace_id = $1`, ns)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM observations WHERE namespace_id = $1`, ns)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM evidence WHERE namespace_id = $1`, ns)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM `+objects.TableName(bulkKind)+` WHERE namespace_id = $1`, ns)
		}
	}
	cleanEvents()
	t.Cleanup(cleanEvents)
	const n = 40
	for _, ns := range []string{nsA, nsB} {
		for i := 0; i < n; i++ {
			id := string(fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)))
			if _, err := e.pool.Exec(e.ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification)
				VALUES (evidence_id_key($1),$2,'erp',$1,'sha256:test','{ops}')`, id, ns); err != nil {
				t.Fatal(err)
			}
		}
	}

	// A: one row at a time, counting refusals as the projection does.
	rowsA := bulkRows(nsA, n)
	var refusedA []int
	var insertedA []bool
	for i, r := range rowsA {
		var ins bool
		var err error
		if r.Event != nil {
			_, ins, err = e.events.RecordEvent(e.ctx, *r.Event)
		} else {
			ins, err = e.events.RecordObservation(e.ctx, *r.Observation)
		}
		if errors.Is(err, domain.ErrKindRefused) {
			refusedA = append(refusedA, i)
		} else if err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
		insertedA = append(insertedA, ins)
	}

	// B: check, then one merge of the writable rows.
	rowsB := bulkRows(nsB, n)
	var refusedB []int
	var insertedB []bool
	err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		verdicts := tx.CheckTypedRows(ctx, rowsB)
		var keep []domain.TypedRow
		var at []int
		for i, v := range verdicts {
			if errors.Is(v, domain.ErrKindRefused) {
				refusedB = append(refusedB, i)
				continue
			}
			if v != nil {
				return fmt.Errorf("row %d invalid: %w", i, v)
			}
			keep = append(keep, rowsB[i])
			at = append(at, i)
		}
		ins, err := tx.MergeTypedRows(ctx, keep)
		if err != nil {
			return err
		}
		insertedB = make([]bool, len(rowsB))
		for j, i := range at {
			insertedB[i] = ins[j]
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(refusedA) != fmt.Sprint(refusedB) || len(refusedA) != 1 {
		t.Fatalf("refusals: row by row %v, bulk %v (want the one undeclared predicate)", refusedA, refusedB)
	}
	if fmt.Sprint(insertedA) != fmt.Sprint(insertedB) {
		t.Fatalf("inserted flags differ:\nrow by row %v\nbulk       %v", insertedA, insertedB)
	}

	// Normalised: the namespace, each namespace's own evidence ids (uuids
	// derived from the namespaced fixture name, D17 step 3) and receipt time
	// (learned_at — the two namespaces' evidence rows were written moments
	// apart) and the observation serial ids an object row's prov cites.
	learned := regexp.MustCompile(`"learned_at": "[^"]*"`)
	obsID := regexp.MustCompile(`"id": "o[0-9]+"`)
	evNorm := map[string]*strings.Replacer{nsA: fixtureEvidenceNormaliser(nsA, n), nsB: fixtureEvidenceNormaliser(nsB, n)}
	norm := func(s, ns string) string {
		s = learned.ReplaceAllString(strings.ReplaceAll(evNorm[ns].Replace(s), ns, "NS"), `"learned_at": "T"`)
		return obsID.ReplaceAllString(s, `"id": "O"`)
	}
	dump := func(ns, q string) string {
		rs, err := e.pool.Query(e.ctx, q, ns)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var b strings.Builder
		for rs.Next() {
			var line string
			if err := rs.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(norm(line, ns) + "\n")
		}
		return b.String()
	}
	for name, q := range map[string]string{
		"observations": `SELECT (to_jsonb(o) - 'id' - 'created_at')::text FROM observations o WHERE namespace_id = $1 ORDER BY ` + objects.SourceRefSQL("o") + `, occurred_at`,
		"events":       `SELECT (to_jsonb(v) - 'id' - 'created_at')::text FROM events v WHERE namespace_id = $1 ORDER BY ` + objects.SourceRefSQL("v"),
		"roles": `SELECT ` + objects.SourceRefSQL("v") + ` || '|' || r.role || '|' || r.entity_id FROM event_roles r JOIN events v ON v.id = r.event_id
			WHERE v.namespace_id = $1 ORDER BY 1`,
		"objects": `SELECT (to_jsonb(t) - 'updated_at')::text FROM ` + objects.TableName(bulkKind) + ` t WHERE namespace_id = $1 ORDER BY entity_id`,
	} {
		a, b := dump(nsA, q), dump(nsB, q)
		if a != b {
			t.Errorf("%s differ between row by row and bulk:\nA:\n%.1500s\nB:\n%.1500s", name, a, b)
		}
		if a == "" {
			t.Errorf("%s: nothing written", name)
		}
	}
	var priced int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1
		AND predicate = 'price' AND value_decimal IS NOT NULL`, nsB).Scan(&priced); err != nil || priced != n {
		t.Errorf("merged decimal observations = %d (%v), want %d", priced, err, n)
	}
	var measured int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1
		AND measurement->>'instrument' = 'scale-7'`, nsB).Scan(&measured); err != nil || measured != n {
		t.Errorf("merged observations carrying their measurement context = %d (%v), want %d", measured, err, n)
	}
	if got := e.rowIn(nsB, "bulkord/O-3"); got["status__text"] != "shipped" {
		t.Errorf("latest by event time after the merge: %v", got)
	}

	// The same chunk again writes nothing new and leaves the objects as they were.
	before := dump(nsB, `SELECT (to_jsonb(t) - 'updated_at')::text FROM `+objects.TableName(bulkKind)+` t WHERE namespace_id = $1 ORDER BY entity_id`)
	err = e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		var keep []domain.TypedRow
		for i, v := range tx.CheckTypedRows(ctx, rowsB) {
			if v == nil {
				keep = append(keep, rowsB[i])
			}
		}
		ins, err := tx.MergeTypedRows(ctx, keep)
		for i, x := range ins {
			if x {
				t.Errorf("re-merged row %d inserted again", i)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	after := dump(nsB, `SELECT (to_jsonb(t) - 'updated_at')::text FROM `+objects.TableName(bulkKind)+` t WHERE namespace_id = $1 ORDER BY entity_id`)
	if before != after {
		t.Errorf("a repeated chunk changed the object rows")
	}
}

// An invalid row in a merge fails the whole merge and writes nothing.
func TestPg_BulkMergeRefusesAnUncheckedChunk(t *testing.T) {
	const ns = "bulkbad"
	e := newEnv(t, ns, []string{bulkKind}, bulkOrder())
	rows := bulkRows(ns, 2)
	err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		_, err := tx.MergeTypedRows(ctx, rows) // includes the refused row
		return err
	})
	if err == nil || !errors.Is(err, domain.ErrKindRefused) {
		t.Fatalf("merge of an unchecked chunk = %v, want the refusal", err)
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1`, ns).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after a refused merge = %d (%v), want 0", n, err)
	}
}

// rowIn is env.row for another namespace.
func (e *env) rowIn(ns, entity string) map[string]any {
	saved := e.ns
	e.ns = ns
	defer func() { e.ns = saved }()
	return e.row(bulkKind, entity)
}
