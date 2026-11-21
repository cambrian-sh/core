package postgres

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0147 D17 step 3 (ENG-2476), through the real stores on a migrated
// database (PG_TEST_DSN, migrations through 0082): evidence ids are stored as
// uuid and digests as bytes, and every writer and reader of an evidence id
// shows exactly the "ev_<uuid>" it was given — evidence (id, revises_id,
// derived_from, content_hash, source_revision, replay, latest-by-key, the
// outbox and its dead/replay reads), observations, events, links (cited and
// supporting), entities, knowledge items, the query plane's guard — while an
// id without that form is refused at write and finds nothing at read (erasure
// by evidence id is covered by the erasure tests, whose fixtures use the
// minted form).

// esPrefix is also the entity kind of the fixture ids ("<esPrefix>/e1"), so it
// must be lowercase snake_case (domain.ValidateEntityKind).
const esPrefix = "evid_d17s3"

type esFixture struct {
	ctx       context.Context
	pool      *pgxpool.Pool
	evidence  *PgEvidenceStore
	events    *PgEventStore
	links     *PgLinkStore
	entities  *PgEntityStore
	knowledge *PgKnowledgeStore
	at        time.Time
}

func newEvidenceStorageFixture(t *testing.T) *esFixture {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	clean := func() {
		for _, q := range []string{
			`DELETE FROM links WHERE source_ref LIKE '` + esPrefix + `%'`,
			`DELETE FROM resolutions WHERE item_id IN (SELECT id FROM knowledge_items WHERE entity_id LIKE '` + esPrefix + `%')`,
			`DELETE FROM knowledge_items WHERE entity_id LIKE '` + esPrefix + `%'`,
			`DELETE FROM events WHERE base_ref LIKE '` + esPrefix + `%'`,
			`DELETE FROM observations WHERE base_ref LIKE '` + esPrefix + `%'`,
			`DELETE FROM entities WHERE id LIKE '` + esPrefix + `%'`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id LIKE '` + esPrefix + `%')`,
			`UPDATE evidence SET revises_id = NULL WHERE source_id LIKE '` + esPrefix + `%'`,
			`DELETE FROM evidence WHERE source_id LIKE '` + esPrefix + `%'`,
		} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	reg, err := domain.NewRelationRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &esFixture{
		ctx: ctx, pool: pool,
		evidence: NewPgEvidenceStore(pool), events: NewPgEventStore(pool, nil),
		links: NewPgLinkStore(pool, reg), entities: NewPgEntityStore(pool, nil),
		knowledge: NewPgKnowledgeStore(pool, nil),
		at:        time.Date(2026, 3, 5, 10, 0, 0, 0, time.UTC),
	}
}

func (f *esFixture) insert(t *testing.T, ev domain.Evidence) domain.EvidenceID {
	t.Helper()
	if ev.SourceID == "" {
		ev.SourceID = esPrefix + ":src"
	}
	if ev.ContentHash == "" {
		ev.ContentHash = domain.CID(strings.Repeat("ab", 32))
	}
	id, _, err := f.evidence.Insert(f.ctx, ev)
	if err != nil {
		t.Fatalf("evidence %s: %v", ev.SourceKey, err)
	}
	return id
}

func TestPg_D17s3_EvidenceRoundTripsThroughTheStore(t *testing.T) {
	f := newEvidenceStorageFixture(t)
	digest := strings.Repeat("ab", 32)
	revDigest := strings.Repeat("cd", 32)

	first := f.insert(t, domain.Evidence{SourceKey: "K1", SourceRevision: revDigest, ContentHash: domain.CID(digest)})
	if _, err := domain.EvidenceStorageKey(first); err != nil {
		t.Fatalf("a minted id has no storage form: %v", err)
	}
	given := domain.NewEvidenceID() // a caller-supplied id of the minted form is kept
	second := f.insert(t, domain.Evidence{ID: given, SourceKey: "K1", SourceRevision: "chg-42",
		ContentHash: "h-not-a-digest", RevisesID: first})
	if second != given {
		t.Fatalf("a caller-supplied id came back as %s, want %s", second, given)
	}
	derived := f.insert(t, domain.Evidence{SourceKey: "K1/page", DerivedFrom: first})

	got, err := f.evidence.Get(f.ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != second || got.RevisesID != first || got.SourceRevision != "chg-42" || got.ContentHash != "h-not-a-digest" {
		t.Errorf("Get(second) = id %s revises %s rev %q hash %q", got.ID, got.RevisesID, got.SourceRevision, got.ContentHash)
	}
	got, err = f.evidence.Get(f.ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != first || got.SourceRevision != revDigest || string(got.ContentHash) != digest || got.RevisesID != "" || got.DerivedFrom != "" {
		t.Errorf("Get(first) = %+v", got)
	}
	if got, err := f.evidence.Get(f.ctx, derived); err != nil || got.DerivedFrom != first {
		t.Errorf("Get(derived).DerivedFrom = %v, %v; want %s", got, err, first)
	}
	// Digests are stored once, as bytes; other strings as text.
	var hashKey, revKey []byte
	var hashText, revText string
	if err := f.pool.QueryRow(f.ctx, `SELECT content_hash_key, content_hash, source_revision_key, source_revision
		FROM evidence WHERE id = evidence_id_key($1)`, string(first)).Scan(&hashKey, &hashText, &revKey, &revText); err != nil {
		t.Fatal(err)
	}
	if len(hashKey) != 32 || hashText != "" || len(revKey) != 32 || revText != "" {
		t.Errorf("digests stored as (%d bytes, %q), (%d bytes, %q); want 32 bytes and no text each", len(hashKey), hashText, len(revKey), revText)
	}

	// A replay — digest revision and change-id revision — is the same row.
	for _, rp := range []struct {
		rev  string
		want domain.EvidenceID
	}{{revDigest, first}, {"chg-42", second}} {
		id, inserted, err := f.evidence.Insert(f.ctx, domain.Evidence{SourceID: esPrefix + ":src", SourceKey: "K1",
			SourceRevision: rp.rev, ContentHash: domain.CID(digest)})
		if err != nil || inserted || id != rp.want {
			t.Errorf("replay of revision %q = (%s, inserted=%v, %v), want (%s, false)", rp.rev, id, inserted, err, rp.want)
		}
	}
	if latest, err := f.evidence.LatestBySourceKey(f.ctx, "default", esPrefix+":src", "K1"); err != nil || latest == nil || latest.ID != second {
		t.Errorf("LatestBySourceKey = %v, %v; want %s", latest, err, second)
	}

	// Ids without a storage form: refused at write, nothing found at read.
	for _, bad := range []domain.EvidenceID{"ev-1", "shadow:K1", "ev_NOT-A-UUID"} {
		if _, _, err := f.evidence.Insert(f.ctx, domain.Evidence{ID: bad, SourceID: esPrefix + ":src", SourceKey: "bad",
			ContentHash: domain.CID(digest)}); !errors.Is(err, domain.ErrEvidenceIDForm) {
			t.Errorf("Insert(id %q) = %v, want ErrEvidenceIDForm", bad, err)
		}
		if _, _, err := f.evidence.Insert(f.ctx, domain.Evidence{SourceID: esPrefix + ":src", SourceKey: "bad",
			RevisesID: bad, ContentHash: domain.CID(digest)}); !errors.Is(err, domain.ErrEvidenceIDForm) {
			t.Errorf("Insert(revises %q) = %v, want ErrEvidenceIDForm", bad, err)
		}
		if _, err := f.evidence.Get(f.ctx, bad); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("Get(%q) = %v, want ErrNoRows", bad, err)
		}
	}

	// The outbox: pending, dead, replayed by evidence id — always "ev_<uuid>".
	var outboxID int64
	pending, err := f.evidence.PendingOutbox(f.ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range pending {
		if it.EvidenceID == first {
			outboxID = it.ID
		}
	}
	if outboxID == 0 {
		t.Fatalf("the first delivery's outbox item is not pending as %s", first)
	}
	if err := f.evidence.RecordOutboxFailure(f.ctx, outboxID, 3, "boom", time.Second, true); err != nil {
		t.Fatal(err)
	}
	dead, err := f.evidence.DeadOutbox(f.ctx, esPrefix+":src", 10)
	if err != nil || len(dead) != 1 || dead[0].EvidenceID != first {
		t.Fatalf("DeadOutbox = %+v, %v; want one item of %s", dead, err, first)
	}
	if none, err := f.evidence.ReplayDeadOutbox(f.ctx, esPrefix+":src", "ev-1"); err != nil || len(none) != 0 {
		t.Errorf("replaying an id without a storage form = %+v, %v; want nothing", none, err)
	}
	replayed, err := f.evidence.ReplayDeadOutbox(f.ctx, esPrefix+":src", first)
	if err != nil || len(replayed) != 1 || replayed[0].EvidenceID != first {
		t.Errorf("ReplayDeadOutbox = %+v, %v", replayed, err)
	}
}

func TestPg_D17s3_EvidenceIDsOfDerivedRowsRoundTrip(t *testing.T) {
	f := newEvidenceStorageFixture(t)
	ev := f.insert(t, domain.Evidence{SourceKey: "K1"})
	support := []domain.EvidenceID{f.insert(t, domain.Evidence{SourceKey: "S2"}), f.insert(t, domain.Evidence{SourceKey: "S1"})}

	// Observation: single row, then the chunk merge.
	ref := esPrefix + ":K1:" + esPrefix + "/e1:p@r1#" + strings.Repeat("ef", 32)
	if ins, err := f.events.RecordObservation(f.ctx, domain.Observation{
		NamespaceID: "default", EntityID: esPrefix + "/e1", Predicate: "p",
		Value: domain.StatementValue{Type: "number", Number: 1}, OccurredAt: f.at, Confidence: 1,
		EvidenceID: ev, SourceRef: ref, TimeBasis: domain.TimeBasisEvent,
	}); err != nil || !ins {
		t.Fatalf("observation: inserted=%v err=%v", ins, err)
	}
	ob, err := f.events.PointLookup(f.ctx, "default", esPrefix+"/e1", "p")
	if err != nil || ob == nil || ob.EvidenceID != ev {
		t.Fatalf("PointLookup evidence = %v, %v; want %s", ob, err, ev)
	}
	var learned, ingested time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT o.learned_at, e.ingested_at FROM observations o JOIN evidence e ON e.id = o.evidence_id
		WHERE o.entity_id = $1`, esPrefix+"/e1").Scan(&learned, &ingested); err != nil {
		t.Fatal(err)
	}
	if !learned.Equal(ingested) {
		t.Errorf("learned_at %s is not the cited evidence's ingested_at %s (learnedAtExpr over the uuid)", learned, ingested)
	}
	var merged []bool
	err = f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		var err error
		merged, err = tx.MergeTypedRows(ctx, []domain.TypedRow{{Observation: &domain.Observation{
			NamespaceID: "default", EntityID: esPrefix + "/e2", Predicate: "p",
			Value: domain.StatementValue{Type: "number", Number: 2}, OccurredAt: f.at, Confidence: 1,
			EvidenceID: ev, SourceRef: esPrefix + ":K2:" + esPrefix + "/e2:p@r1", TimeBasis: domain.TimeBasisEvent,
		}}})
		return err
	})
	if err != nil || len(merged) != 1 || !merged[0] {
		t.Fatalf("chunk merge = %v, %v", merged, err)
	}
	if ob, err := f.events.PointLookup(f.ctx, "default", esPrefix+"/e2", "p"); err != nil || ob == nil || ob.EvidenceID != ev {
		t.Errorf("merged observation evidence = %v, %v; want %s", ob, err, ev)
	}
	if _, err := f.events.RecordObservation(f.ctx, domain.Observation{
		NamespaceID: "default", EntityID: esPrefix + "/e3", Predicate: "p",
		Value: domain.StatementValue{Type: "number", Number: 1}, OccurredAt: f.at, Confidence: 1,
		EvidenceID: "ev-1", SourceRef: esPrefix + ":K3", TimeBasis: domain.TimeBasisEvent,
	}); !errors.Is(err, domain.ErrEvidenceIDForm) {
		t.Errorf("an observation citing an id without a storage form = %v, want ErrEvidenceIDForm", err)
	}

	// Event.
	if _, ins, err := f.events.RecordEvent(f.ctx, domain.Event{
		NamespaceID: "default", Type: "shipped", OccurredAt: f.at, EvidenceID: ev,
		SourceRef: esPrefix + ":K1@r1", TimeBasis: domain.TimeBasisEvent,
		Roles: []domain.EventRole{{Role: "subject", EntityID: esPrefix + "/e1"}},
	}); err != nil || !ins {
		t.Fatalf("event: inserted=%v err=%v", ins, err)
	}
	evs, err := f.events.EventsForEntity(f.ctx, "default", esPrefix+"/e1", f.at.Add(-time.Hour), f.at.Add(time.Hour))
	if err != nil || len(evs) != 1 || evs[0].EvidenceID != ev {
		t.Fatalf("EventsForEntity = %+v, %v; want one event citing %s", evs, err, ev)
	}

	// Entity.
	if _, err := f.entities.EnsureEntity(f.ctx, domain.Entity{ID: esPrefix + "/e1", FirstSeenEvidence: ev}); err != nil {
		t.Fatal(err)
	}
	if e, ok, err := f.entities.GetEntity(f.ctx, "default", esPrefix+"/e1"); err != nil || !ok || e.FirstSeenEvidence != ev {
		t.Errorf("GetEntity first seen = %+v, %v, %v; want %s", e, ok, err, ev)
	}

	// Link: cited and supporting evidence, sorted and without the cited id.
	link := domain.Link{
		NamespaceID: "default", Family: domain.LinkFamilyIdentity,
		FromRef: domain.EntityRef(esPrefix + "/e1"), ToRef: domain.EntityRef(esPrefix + "/e2"),
		Relation: domain.RelationSameAs, State: domain.LinkStateCandidate, Mechanism: domain.LinkMechanismScored,
		EvidenceID: ev, AssertedBy: "test", Producer: esPrefix + "@1", SourceRef: esPrefix + "-l1",
		SupportingEvidence: append([]domain.EvidenceID{ev}, support...),
	}
	if _, err := f.links.PutLink(f.ctx, link); err != nil {
		t.Fatalf("link: %v", err)
	}
	stored, err := scanLink(f.pool.QueryRow(f.ctx, `SELECT `+linkColumns+` FROM links WHERE source_ref = $1`, esPrefix+"-l1"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{string(support[0]), string(support[1])}
	sort.Strings(want)
	if stored.EvidenceID != ev || len(stored.SupportingEvidence) != 2 ||
		string(stored.SupportingEvidence[0]) != want[0] || string(stored.SupportingEvidence[1]) != want[1] {
		t.Errorf("link read back cited %s supporting %v; want %s %v", stored.EvidenceID, stored.SupportingEvidence, ev, want)
	}
	bad := link
	bad.SourceRef, bad.SupportingEvidence = esPrefix+"-l2", []domain.EvidenceID{"ev-1"}
	if _, err := f.links.PutLink(f.ctx, bad); !errors.Is(err, domain.ErrEvidenceIDForm) {
		t.Errorf("a link supported by an id without a storage form = %v, want ErrEvidenceIDForm", err)
	}

	// Knowledge item.
	id, _, err := f.knowledge.PutItem(f.ctx, domain.KnowledgeItem{
		NamespaceID: "default", Kind: "note", EntityID: esPrefix + "/e1", AssertedBy: "test", AssertedAt: f.at,
		SourceRef: esPrefix + "-k1", EvidenceID: ev,
		Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "open"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if it, err := f.knowledge.GetItem(f.ctx, id); err != nil || it == nil || it.EvidenceID != ev {
		t.Errorf("GetItem evidence = %v, %v; want %s", it, err, ev)
	}

	// The query plane's guard resolves the rendered ids to their evidence rows.
	plane := &PgQueryPlane{pool: f.pool}
	tags, err := plane.evidenceTags(f.ctx, []string{string(ev), "ev-1", string(support[0])})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tags[string(ev)]; !ok || len(tags) != 2 {
		t.Errorf("evidenceTags keys = %v, want the two stored ids (ev-1 resolves to nothing)", tags)
	}
	// The SQL rendering and the scan agree with the Go form.
	var rendered string
	if err := f.pool.QueryRow(f.ctx, `SELECT `+objects.EvidenceIDOrEmptySQL("o.evidence_id")+` FROM observations o WHERE entity_id = $1`,
		esPrefix+"/e1").Scan(&rendered); err != nil || rendered != string(ev) {
		t.Errorf("rendered observation evidence = %q, %v; want %s", rendered, err, ev)
	}
}
