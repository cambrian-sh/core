package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2624 against real Postgres: a participant that asks for the knowledge items an
// evidence erasure reaches receives them inside the erase transaction, before core
// deletes them: the item deriving from the evidence and the item citing it in a span
// citation, never an item of other evidence. A plain participant is not handed items.

type lctestItemsParticipant struct {
	lctestParticipant
	got []domain.ErasedKnowledgeItem
	// alive counts, inside the transaction, how many handed items still exist.
	alive int64
}

func (p *lctestItemsParticipant) EraseKnowledgeItems(ctx context.Context, tx domain.ErasureTx, items []domain.ErasedKnowledgeItem) (map[string]int, error) {
	p.got = append(p.got, items...)
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, string(it.ID))
	}
	// An UPDATE that changes nothing reports how many of the rows are still there.
	n, err := tx.Exec(ctx, `UPDATE knowledge_items SET kind = kind WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	p.alive = n
	return map[string]int{"lctest_item_marks": len(items)}, nil
}

func TestPg_Erase_KnowledgeItemsParticipantGetsItemsBeforeDeletion(t *testing.T) {
	a, ks, er0, ctx := newErasureStore(t)
	seedLifecycleDoc(t, a, ks, ctx, "lctest-k1", "agent:a", erasureSecret, "dg-k1", 1)
	seedErasureEvidence(t, a, ctx, "lctest-k1")
	seedLifecycleDoc(t, a, ks, ctx, "lctest-k2", "agent:a", "k2", "dg-k2", 1)
	seedErasureEvidence(t, a, ctx, "lctest-k2")
	ev1, ev2 := fixtureEvidenceID("lctest-k1-ev"), fixtureEvidenceID("lctest-k2-ev")
	t.Cleanup(func() {
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM resolutions WHERE kind = 'lctest.item'`)     // best-effort scratch cleanup
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM knowledge_items WHERE kind = 'lctest.item'`) // best-effort scratch cleanup
	})
	at := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	put := func(entity string, evidence domain.EvidenceID, cites ...domain.EvidenceID) domain.KnowledgeItemID {
		t.Helper()
		it := domain.KnowledgeItem{Kind: "lctest.item", EntityID: entity, EvidenceID: evidence, AssertedBy: "agent:a", AssertedAt: at,
			SourceRef: entity, Values: []domain.StatementValue{{Predicate: "note", Type: "text", Text: "x"}}}
		for _, c := range cites {
			it.Citations = append(it.Citations, domain.Citation{EvidenceID: c, Span: "A1"})
		}
		id, _, err := ks.PutItem(ctx, it)
		if err != nil {
			t.Fatalf("put %s: %v", entity, err)
		}
		return id
	}
	derived := put("lctest/derived", ev1)
	cited := put("lctest/cited", ev2, ev2, ev1)
	other := put("lctest/other", ev2)

	parts := &lctestItemsParticipant{}
	er := NewPgErasureStore(er0.l, WithErasureParticipants(lctestParticipant{}, parts))
	execSQL(t, a, ctx, `CREATE TABLE lctest_premium_ref (evidence_id UUID REFERENCES evidence(id))`)
	rec, err := er.Erase(ctx, erasureReq("lctest-op", domain.ErasureSelector{DocumentIDs: []string{"lctest-k1"}}))
	if err != nil {
		t.Fatalf("Erase: %v", err)
	}
	want := map[domain.KnowledgeItemID]string{derived: "lctest/derived", cited: "lctest/cited"}
	if len(parts.got) != len(want) {
		t.Fatalf("participant got %+v; want the derived and the citing item", parts.got)
	}
	for _, it := range parts.got {
		if want[it.ID] != it.EntityID || it.Kind != "lctest.item" || it.Namespace != "default" {
			t.Fatalf("unexpected hand-off %+v", it)
		}
	}
	if parts.got[0].ID > parts.got[1].ID {
		t.Fatalf("items not sorted by id: %+v", parts.got)
	}
	if parts.alive != 2 {
		t.Fatalf("%d handed items existed inside the transaction; want both, before deletion", parts.alive)
	}
	if rec.Counts["lctest_item_marks"] != 2 {
		t.Fatalf("counts = %v; want the participant's count merged", rec.Counts)
	}
	if countRows(t, a, ctx, `SELECT count(*) FROM knowledge_items WHERE id = ANY($1)`, []string{string(derived), string(cited)}) != 0 ||
		countRows(t, a, ctx, `SELECT count(*) FROM knowledge_items WHERE id = $1`, string(other)) != 1 {
		t.Fatal("the erase must remove exactly the items of the erased evidence")
	}
}
