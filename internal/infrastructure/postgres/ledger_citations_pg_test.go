package postgres

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0161 D10 on the store (migration 0075): a citation's revisions are those
// the answer stated plus those of the cited objects' rows that existed when
// the entry was stored — events by their roles included, rows written later
// excluded; a superseded retirement of an EVENT's rows marks too; the first
// mark is kept; a retried Put keeps the stored revisions.
func TestPg_LedgerCitationsResolveAndMarkOnce(t *testing.T) {
	st, _, ctx := newLedgerStore(t)
	pool := st.pool
	const ns = "pgled-cite-test"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM typed_row_retirement_log WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirements WHERE namespace_id = $1`,
			`DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE namespace_id = $1)`,
			`DELETE FROM events WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`,
		} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of the test namespace
		}
	}
	clean()
	t.Cleanup(clean)
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties)
		VALUES (evidence_id_key($2), $1, 'ingress:wms', 'k', 'sha256:test', '{}', '{}')`, ns, string(fixtureEvidenceID("pgled-cite-ev"))); err != nil {
		t.Fatal(err)
	}
	events := NewPgEventStore(pool, nil)
	shipped := func(ref string, rev int) {
		if _, _, err := events.RecordEvent(ctx, domain.Event{NamespaceID: ns, Type: "pgled_shipped", OccurredAt: time.Now().UTC(),
			EvidenceID: fixtureEvidenceID("pgled-cite-ev"), SourceRef: ref, Roles: []domain.EventRole{{Role: "order", EntityID: "order/S1"}},
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: rev, SourceRevision: "h"}}); err != nil {
			t.Fatal(err)
		}
	}
	r3 := "wms/S1@r3#h"
	shipped(r3, 3)
	var stored time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	shipped("wms/S1@r7#h", 7) // written after the read: not the read's input

	e := pgEntry("led_pgled_cite", domain.LedgerToolResult, "pgled-run", "pgled-turn", -1, "", `{"ok":true}`, time.Now().Add(time.Hour))
	e.CreatedAt = stored
	e.Surface = domain.LedgerSurfaceMCP // ENG-2827: stored and read back
	e.Citations = []domain.LedgerReadCitation{{Read: domain.CitedReadGetObject, Namespace: ns, At: stored, View: domain.ObjectViewObserved,
		EntityIDs: []string{"order/S1"}, MappingRevisions: []domain.LedgerCitedRevision{{Source: "ingress:erp", Revision: 2}}}}
	if err := st.Put(ctx, e); err != nil {
		t.Fatal(err)
	}
	dup := e
	dup.Citations = nil
	if err := st.Put(ctx, dup); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, e.ID)
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.Surface != domain.LedgerSurfaceMCP {
		t.Fatalf("surface = %q, want %q", got.Surface, domain.LedgerSurfaceMCP)
	}
	want := []domain.LedgerCitedRevision{{Source: "ingress:erp", Revision: 2}, {Source: "ingress:wms", Revision: 3}}
	if len(got.Citations) != 1 || !reflect.DeepEqual(got.Citations[0].MappingRevisions, want) || got.Citations[0].View != domain.ObjectViewObserved {
		t.Fatalf("citations = %+v, want stated erp r2 + resolved wms r3 (not r7)", got.Citations)
	}
	rows, err := st.Find(ctx, domain.LedgerQuery{RunID: "pgled-run"})
	if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0].Citations[0].MappingRevisions, want) {
		t.Fatalf("find: %+v %v", rows, err)
	}

	if _, err := events.RetireRows(ctx, ns, []string{r3}, domain.RetireSuperseded, "mapping_revision:4"); err != nil {
		t.Fatal(err)
	}
	got, _ = st.Get(ctx, e.ID)
	if got.InputsRepaired == nil || got.InputsRepaired.By != "mapping_revision:4" {
		t.Fatalf("after the event's repair: inputs_repaired = %+v", got.InputsRepaired)
	}
	first := *got.InputsRepaired
	// A reinstate and a second repair keep the first mark.
	if _, err := events.ReinstateRows(ctx, ns, []string{r3}); err != nil {
		t.Fatal(err)
	}
	if _, err := events.RetireRows(ctx, ns, []string{r3}, domain.RetireSuperseded, "mapping_revision:5"); err != nil {
		t.Fatal(err)
	}
	got, _ = st.Get(ctx, e.ID)
	if got.InputsRepaired == nil || *got.InputsRepaired != first {
		t.Fatalf("a second repair replaced the first mark: %+v, want %+v", got.InputsRepaired, first)
	}
}
