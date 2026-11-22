package postgres

// ENG-2651, migration 0092: every typed row records the connected source it came
// from — its evidence's source_id, copied by the store inside the insert on the
// per-row and the chunk-merge paths — and the query plane hands it out with the
// row (point, events, catalog entities). Reuses the value identity fixture.

import (
	"context"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

func TestPg_TypedRowLogicalSource_EveryWritePathRecordsTheEvidenceSource(t *testing.T) {
	f := newValueIdentityFixture(t)
	const src = viPrefix + ":erp" // evidenceRow's source_id
	evA := f.evidenceRow(t, "SO-LS1", "rev-ls-a")
	evB := f.evidenceRow(t, "SO-LS2", "rev-ls-b")

	// Per-row observation and event.
	f.observe(t, evA, viPrefix+":SO-LS1:vi-l0/ls-1:ship_days@r1#rev-ls-a", "vi-l0/ls-1", 4, domain.TimeBasisEvent)
	if _, _, err := f.events.RecordEvent(f.ctx, domain.Event{NamespaceID: "default", Type: "ls_shipped", OccurredAt: f.at,
		EvidenceID: evA, SourceRef: viPrefix + ":SO-LS1:ls_shipped@r1#rev-ls-a",
		Roles: []domain.EventRole{{Role: "order", EntityID: "vi-l0/ls-1"}}}); err != nil {
		t.Fatal(err)
	}
	// Chunk merge: an observation and an event; a writer's own LogicalSource is ignored.
	ob := f.obs(evB, viPrefix+":SO-LS2:vi-l0/ls-2:ship_days@r1#rev-ls-b", "vi-l0/ls-2", 9)
	ob.LogicalSource = "forged:source"
	ev := domain.Event{ID: "evt_ls_merge", NamespaceID: "default", Type: "ls_shipped", OccurredAt: f.at, EvidenceID: evB,
		SourceRef: viPrefix + ":SO-LS2:ls_shipped@r1#rev-ls-b", Roles: []domain.EventRole{{Role: "order", EntityID: "vi-l0/ls-2"}}}
	if err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		_, err := tx.MergeTypedRows(ctx, []domain.TypedRow{{Observation: &ob}, {Event: &ev}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// An observation with no evidence records no source.
	if _, err := f.events.RecordObservation(f.ctx, domain.Observation{NamespaceID: "default", EntityID: "vi-l0/ls-3",
		Predicate: "ship_days", Value: domain.StatementValue{Type: "number", Number: 1}, OccurredAt: f.at, Confidence: 1,
		SourceRef: viPrefix + ":none:vi-l0/ls-3:ship_days"}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ q, arg, want string }{
		{`SELECT COALESCE(logical_source, '') FROM observations WHERE entity_id = $1`, "vi-l0/ls-1", src},
		{`SELECT COALESCE(logical_source, '') FROM observations WHERE entity_id = $1`, "vi-l0/ls-2", src},
		{`SELECT COALESCE(logical_source, '') FROM observations WHERE entity_id = $1`, "vi-l0/ls-3", ""},
		{`SELECT COALESCE(e.logical_source, '') FROM events e JOIN event_roles r ON r.event_id = e.id WHERE r.entity_id = $1`, "vi-l0/ls-1", src},
		{`SELECT COALESCE(e.logical_source, '') FROM events e JOIN event_roles r ON r.event_id = e.id WHERE r.entity_id = $1`, "vi-l0/ls-2", src},
	} {
		var got string
		if err := f.pool.QueryRow(f.ctx, c.q, c.arg).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.arg, err)
		}
		if got != c.want {
			t.Errorf("%s: logical_source = %q, want %q", c.arg, got, c.want)
		}
	}

	// The query plane hands the source out with the row, under a filtered scope.
	scope := &domain.TagPredicate{ForbiddenTags: []string{"nothing-forbidden"}}
	pt, err := f.plane.Query(f.ctx, domain.KnowledgeQuery{Kind: domain.QueryPoint, EntityID: "vi-l0/ls-2", Predicate: "ship_days"}, scope)
	if err != nil || len(pt.Rows) != 1 || pt.Rows[0]["logical_source"] != src {
		t.Fatalf("point row = %+v, %v", pt.Rows, err)
	}
	evs, err := f.plane.Query(f.ctx, domain.KnowledgeQuery{Kind: domain.QueryEvents, EntityID: "vi-l0/ls-1",
		From: f.at.AddDate(0, 0, -1), To: f.at.AddDate(0, 0, 1)}, scope)
	if err != nil || len(evs.Rows) != 1 || evs.Rows[0]["logical_source"] != src {
		t.Fatalf("event rows = %+v, %v", evs.Rows, err)
	}
	// A row whose source is unknown (written before 0092 with its evidence
	// gone) makes its entity's source unnamed.
	if _, err := f.pool.Exec(f.ctx, `UPDATE observations SET logical_source = NULL WHERE entity_id = 'vi-l0/ls-2'`); err != nil {
		t.Fatal(err)
	}
	ents, err := f.plane.Catalog(scope).Entities(f.ctx, domain.EntityFilter{IDs: []string{"vi-l0/ls-1", "vi-l0/ls-2"}, Limit: 5})
	if err != nil || len(ents) != 2 {
		t.Fatalf("catalog = %+v, %v", ents, err)
	}
	for _, e := range ents {
		switch e.ID {
		case "vi-l0/ls-1":
			if e.UnnamedSource || !slices.Equal(e.Sources, []string{src}) {
				t.Errorf("ls-1 sources = %+v", e)
			}
		case "vi-l0/ls-2":
			if !e.UnnamedSource || len(e.Sources) != 0 {
				t.Errorf("ls-2 (source unknown) sources = %+v", e)
			}
		}
	}
}
