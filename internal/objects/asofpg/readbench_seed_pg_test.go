package asofpg_test

import (
	"context"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// ENG-2716: the read benchmark's history has the shape ingest writes — one
// evidence row per delivery and one entity handle per object — not three
// shared evidence rows and no handles. Seeds a tiny history (no timing, no
// benchmark run) and checks the shape, then reads one object through the real
// as-of path so the mint takes part in existence.
func TestPg_ReadBenchSeed_EvidencePerDeliveryAndEntityHandles(t *testing.T) {
	pool, ctx := pgPoolIn(t, "objects_readbench_seed_pg_test", 2)
	const ns = "rb-seed-test"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM links WHERE namespace_id = $1`, `DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirement_log WHERE namespace_id = $1`, `DELETE FROM typed_row_retirements WHERE namespace_id = $1`,
			`DELETE FROM entities WHERE namespace_id = $1`, `DELETE FROM evidence WHERE namespace_id = $1`} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of the test namespace
		}
	}
	clean()
	t.Cleanup(clean)
	p := readBenchParams{Objects: 20, Customers: 2, SeriesPoints: 50, Seed: 1, Changes: 4, Years: 1}
	p.Start = time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	p.End = p.Start.AddDate(p.Years, 0, 0)
	readBenchSeed(t, ctx, pool, ns, p)

	var evidence, deliveries, mismatched, handles, objectsSeen, badMints int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM evidence WHERE namespace_id = $1),
		(SELECT count(DISTINCT evidence_id) FROM observations WHERE namespace_id = $1),
		(SELECT count(*) FROM observations o LEFT JOIN evidence e ON e.id = o.evidence_id
		  WHERE o.namespace_id = $1 AND (e.id IS NULL OR o.logical_source IS DISTINCT FROM e.source_id)),
		(SELECT count(*) FROM entities WHERE namespace_id = $1),
		(SELECT count(DISTINCT entity_id) FROM observations WHERE namespace_id = $1),
		(SELECT count(*) FROM entities en WHERE en.namespace_id = $1 AND (en.first_seen_evidence IS NULL OR en.created_at >
		  (SELECT min(o.created_at) FROM observations o WHERE o.namespace_id = $1 AND o.entity_id = en.id)))`, ns).
		Scan(&evidence, &deliveries, &mismatched, &handles, &objectsSeen, &badMints); err != nil {
		t.Fatal(err)
	}
	// Items x sources x changes, customers, series points, the tombstone.
	wantEvidence := p.Objects*3*p.Changes + p.Customers + p.SeriesPoints + 1
	if evidence != wantEvidence || deliveries != wantEvidence-1 {
		t.Fatalf("evidence rows %d, cited by observations %d; want %d and %d (one per delivery)", evidence, deliveries, wantEvidence, wantEvidence-1)
	}
	if mismatched != 0 {
		t.Fatalf("%d observations cite no evidence or a logical_source other than their evidence's source", mismatched)
	}
	if handles != objectsSeen || handles != p.Objects+p.Customers+1 || badMints != 0 {
		t.Fatalf("entity handles %d for %d objects (want %d), %d minted without evidence or after their first row",
			handles, objectsSeen, p.Objects+p.Customers+1, badMints)
	}

	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: readBenchKinds(), Relations: []domain.RelationSpec{
		{Name: "rb_rel", Family: domain.LinkFamilyRelation, FromKind: "rbitem", ToKind: "rbcust"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := objects.NewReader(pool, o, o)
	v, err := reader.GetAsOf(ctx, domain.ScopeMaintenance, ns, "rbitem/I-3", domain.ObjectAsOf{At: p.End, View: domain.ObjectViewObserved})
	if err != nil {
		t.Fatalf("as-of read of a seeded item: %v", err)
	}
	if len(v.Properties) == 0 {
		t.Fatal("the seeded item has no properties as of the end of its history")
	}
	if _, err := reader.GetAsOf(ctx, domain.ScopeMaintenance, ns, "rbitem/I-3",
		domain.ObjectAsOf{At: p.Start.Add(-time.Hour), View: domain.ObjectViewObserved}); err != domain.ErrObjectNotFound {
		t.Fatalf("before its mint the item must not exist, got %v", err)
	}
}
