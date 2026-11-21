package postgres

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// recordingRepair is a domain.InputsRepairedParticipant that records what it
// is handed and writes through the retirement's transaction (so a rollback
// would undo it), optionally failing.
type recordingRepair struct {
	calls []repairCall
	fail  error
}

type repairCall struct {
	namespace string
	repaired  []domain.LedgerCitedRevision
	by        string
}

func (r *recordingRepair) Name() string { return "recording" }

func (r *recordingRepair) MarkInputsRepaired(ctx context.Context, tx domain.ErasureTx, namespace string, repaired []domain.LedgerCitedRevision, by string) (int64, error) {
	r.calls = append(r.calls, repairCall{namespace: namespace, repaired: append([]domain.LedgerCitedRevision(nil), repaired...), by: by})
	if r.fail != nil {
		return 0, r.fail
	}
	return tx.Exec(ctx, `SELECT 1`)
}

// ADR-0161 D10 for plugin records (T-20261121-a-mapping-repair-does-not-mark-method-citations):
// a superseded retirement hands its participants, in its own transaction, the
// (source, mapping revision) pairs the retired rows were written by — the
// same pairs it marks ledger entries by. A source-side deletion hands them
// nothing; a failing participant rolls the retirement back.
func TestPg_RepairParticipantsGetTheRepairedRevisions(t *testing.T) {
	st, _, ctx := newLedgerStore(t)
	pool := st.pool
	const ns = "pgrepair-part-test"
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
		VALUES (evidence_id_key($2), $1, 'ingress:wms', 'k', 'sha256:test', '{}', '{}')`, ns, string(fixtureEvidenceID("pgrepair-ev"))); err != nil {
		t.Fatal(err)
	}
	part := &recordingRepair{}
	events := NewPgEventStore(pool, nil, WithRepairParticipants(nil, part))
	shipped := func(ref string, rev int) {
		if _, _, err := events.RecordEvent(ctx, domain.Event{NamespaceID: ns, Type: "pgrepair_shipped", OccurredAt: time.Now().UTC(),
			EvidenceID: fixtureEvidenceID("pgrepair-ev"), SourceRef: ref, Roles: []domain.EventRole{{Role: "order", EntityID: "order/R1"}},
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: rev, SourceRevision: "h"}}); err != nil {
			t.Fatal(err)
		}
	}
	r3, r5 := "wms/R1@r3#h", "wms/R2@r5#h"
	shipped(r3, 3)
	shipped(r5, 5)

	// A source-side deletion is not a repair.
	if _, err := events.RetireRows(ctx, ns, []string{r5}, domain.RetireSourceDeleted, "tomb"); err != nil {
		t.Fatal(err)
	}
	if len(part.calls) != 0 {
		t.Fatalf("a source deletion reached the participant: %+v", part.calls)
	}

	// A failing participant rolls the repair's retirement back.
	part.fail = errors.New("boom")
	if _, err := events.RetireRows(ctx, ns, []string{r3}, domain.RetireSuperseded, "mapping_revision:4"); err == nil {
		t.Fatal("a failing participant did not fail the retirement")
	}
	var retired int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM typed_row_retirements WHERE namespace_id = $1 AND reason = $2`,
		ns, domain.RetireSuperseded).Scan(&retired); err != nil {
		t.Fatal(err)
	}
	if retired != 0 {
		t.Fatalf("the retirement committed although its participant failed (%d rows)", retired)
	}

	part.fail, part.calls = nil, nil
	if _, err := events.RetireRows(ctx, ns, []string{r3}, domain.RetireSuperseded, "mapping_revision:4"); err != nil {
		t.Fatal(err)
	}
	want := []repairCall{{namespace: ns, repaired: []domain.LedgerCitedRevision{{Source: "ingress:wms", Revision: 3}}, by: "mapping_revision:4"}}
	if !reflect.DeepEqual(part.calls, want) {
		t.Fatalf("participant calls = %+v, want %+v", part.calls, want)
	}
}
