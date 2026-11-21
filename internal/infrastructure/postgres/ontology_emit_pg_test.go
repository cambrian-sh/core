package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0168 D1 for the writes outside the projector's typed-row transaction
// (ENG-2607): a standalone typed-row write, a retirement and a reinstatement,
// a knowledge re-derivation or erasure, an evidence erasure — each puts one
// event per changed object into the outbox in its own transaction, through
// recordObjectChangesTx.

type oceNS struct {
	t    *testing.T
	pool *pgxpool.Pool
	ctx  context.Context
	ns   string
}

func newOceNS(t *testing.T, prefix string) *oceNS {
	t.Helper()
	pool, ctx := oceTestPool(t)
	o := &oceNS{t: t, pool: pool, ctx: ctx, ns: prefix + "-" + uuid.NewString()[:8]}
	clean := func() {
		for _, q := range []string{
			`DELETE FROM ontology_change_outbox WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirement_log WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirements WHERE namespace_id = $1`,
			`DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE namespace_id = $1)`,
			`DELETE FROM events WHERE namespace_id = $1`,
			`DELETE FROM resolutions WHERE namespace_id = $1`,
			`DELETE FROM statement_values WHERE item_id IN (SELECT id FROM knowledge_items WHERE namespace_id = $1)`,
			`DELETE FROM knowledge_items WHERE namespace_id = $1`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE namespace_id = $1)`,
			`DELETE FROM evidence WHERE namespace_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, o.ns); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return o
}

func (o *oceNS) evidence(source, key string) domain.EvidenceID {
	o.t.Helper()
	id, _, err := NewPgEvidenceStore(o.pool).Insert(o.ctx, domain.Evidence{NamespaceID: o.ns, SourceID: source, SourceKey: key,
		SourceRevision: "1", ContentHash: domain.CID("sha256:oce-" + o.ns + key), Classification: []string{}})
	if err != nil {
		o.t.Fatal(err)
	}
	return id
}

func (o *oceNS) rows() []domain.OntologyChangeEvent {
	o.t.Helper()
	var out []domain.OntologyChangeEvent
	for _, e := range oceRows(o.t, o.pool, "") {
		if e.NamespaceID == o.ns {
			out = append(out, e)
		}
	}
	return out
}

func (o *oceNS) clearOutbox() {
	o.t.Helper()
	if _, err := o.pool.Exec(o.ctx, `DELETE FROM ontology_change_outbox WHERE namespace_id = $1`, o.ns); err != nil {
		o.t.Fatal(err)
	}
}

func props(e domain.OntologyChangeEvent) string {
	s := ""
	for i, p := range e.ChangedProperties {
		if i > 0 {
			s += ","
		}
		s += p
	}
	return s
}

// A standalone RecordObservation / RecordEvent (the legacy substrate
// transformer, chat capture) emits one event per object a fresh row changed,
// with the origin the writer set; a replay or a row with no evidence adds none.
func TestPg_A8_D1_StandaloneTypedRowWritesEmit(t *testing.T) {
	o := newOceNS(t, "oce-solo")
	events := NewPgEventStore(o.pool, nil)
	ev := o.evidence("ingress:legacy", "W-1")
	at := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	ob := domain.Observation{NamespaceID: o.ns, EntityID: "ocwork/W1", Predicate: "status", OccurredAt: at, EvidenceID: ev, SourceRef: "w1/status",
		Value: domain.StatementValue{Predicate: "status", Type: "text", Text: "open"}}
	for i := 0; i < 2; i++ { // the second is a replay
		if _, err := events.RecordObservation(o.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	got := o.rows()
	if len(got) != 1 || got[0].ObjectID != "ocwork/W1" || got[0].Kind != "ocwork" || props(got[0]) != "status" ||
		got[0].LogicalSource != "ingress:legacy" || got[0].Origin != domain.OntologyOriginLive || !got[0].EventTime.Equal(at) {
		t.Fatalf("standalone observation: %+v, want one live event for ocwork/W1 status", got)
	}
	// No evidence behind the row: not an evidence-backed write, no event.
	if _, err := events.RecordObservation(o.ctx, domain.Observation{NamespaceID: o.ns, EntityID: "ocwork/W2", Predicate: "status",
		OccurredAt: at, SourceRef: "w2/status", Value: domain.StatementValue{Predicate: "status", Type: "text", Text: "x"}}); err != nil {
		t.Fatal(err)
	}
	// A fill writer's origin travels with the context.
	ev2 := o.evidence("ingress:legacy", "W-3")
	if _, err := events.RecordObservation(domain.WithOntologyOrigin(o.ctx, domain.OntologyOriginFill), domain.Observation{NamespaceID: o.ns,
		EntityID: "ocwork/W3", Predicate: "status", OccurredAt: at, EvidenceID: ev2, SourceRef: "w3/status",
		Value: domain.StatementValue{Predicate: "status", Type: "text", Text: "done"}}); err != nil {
		t.Fatal(err)
	}
	// An event: one per role entity, named "event:<type>".
	ev3 := o.evidence("chat", "msg-1")
	if _, _, err := events.RecordEvent(o.ctx, domain.Event{NamespaceID: o.ns, Type: "message", OccurredAt: at, EvidenceID: ev3, SourceRef: "msg-1",
		Roles: []domain.EventRole{{Role: "author", EntityID: "ocuser/U1"}, {Role: "thread", EntityID: "octhread/T1"}}}); err != nil {
		t.Fatal(err)
	}
	got = o.rows()
	if len(got) != 4 {
		t.Fatalf("after the fill and the event: %d events, want 4: %+v", len(got), got)
	}
	if got[1].ObjectID != "ocwork/W3" || got[1].Origin != domain.OntologyOriginFill {
		t.Errorf("fill write: %+v, want origin fill", got[1])
	}
	for _, e := range got[2:] {
		if props(e) != "event:message" || e.LogicalSource != "chat" || (e.ObjectID != "ocuser/U1" && e.ObjectID != "octhread/T1") {
			t.Errorf("event row: %+v", e)
		}
	}
}

// A retirement and a reinstatement emit one event per object whose rows the
// statement changed, inside the caller's transaction (a rollback leaves none);
// a no-op statement emits nothing; a superseding retirement defaults to origin
// repair, the writer's origin wins.
func TestPg_A8_D1_RetireAndReinstateEmit(t *testing.T) {
	o := newOceNS(t, "oce-retire")
	events := NewPgEventStore(o.pool, nil)
	ev := o.evidence("ingress:erp", "SO-1")
	at := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	var refs []string
	for _, w := range []struct{ entity, pred, ref string }{
		{"ocorder/SO1", "qty", "so1/qty@r1"}, {"ocorder/SO1", "status", "so1/status@r1"}, {"ocorder/SO2", "qty", "so2/qty@r1"},
	} {
		if _, err := events.RecordObservation(o.ctx, domain.Observation{NamespaceID: o.ns, EntityID: w.entity, Predicate: w.pred,
			OccurredAt: at, EvidenceID: ev, SourceRef: w.ref,
			Value: domain.StatementValue{Predicate: w.pred, Type: "text", Text: "v"}}); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, w.ref)
	}
	o.clearOutbox()

	// Inside a typed-row transaction that rolls back: nothing.
	err := events.InTypedRowTx(o.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if _, err := tx.RetireRows(ctx, o.ns, refs, domain.RetireSuperseded, "mapping_revision:2"); err != nil {
			return err
		}
		return errors.New("injected rollback")
	})
	if err == nil || len(o.rows()) != 0 {
		t.Fatalf("rolled-back retirement: err %v, events %+v", err, o.rows())
	}
	// Committed: one event per object.
	if err := events.InTypedRowTx(o.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		_, err := tx.RetireRows(ctx, o.ns, refs[:2], domain.RetireSuperseded, "mapping_revision:2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got := o.rows()
	if len(got) != 1 || got[0].ObjectID != "ocorder/SO1" || props(got[0]) != "qty,status" || got[0].Origin != domain.OntologyOriginRepair ||
		got[0].LogicalSource != "ingress:erp" {
		t.Fatalf("superseding retirement: %+v, want one repair event for ocorder/SO1 (qty,status)", got)
	}
	// Retiring the same rows again changes nothing: no event.
	if _, err := events.RetireRows(o.ctx, o.ns, refs[:2], domain.RetireSuperseded, "mapping_revision:2"); err != nil {
		t.Fatal(err)
	}
	if n := len(o.rows()); n != 1 {
		t.Errorf("a no-op retirement added events: %d", n)
	}
	// A deletion found by a live reconciliation: the writer's origin.
	if _, err := events.RetireRows(domain.WithOntologyOrigin(o.ctx, domain.OntologyOriginLive), o.ns, refs[2:], domain.RetireSourceDeleted, "ev_tomb"); err != nil {
		t.Fatal(err)
	}
	got = o.rows()
	if len(got) != 2 || got[1].ObjectID != "ocorder/SO2" || got[1].Origin != domain.OntologyOriginLive {
		t.Fatalf("source deletion: %+v", got)
	}
	// Reinstating SO1's rows: one event, its own key family.
	if _, err := events.ReinstateRows(o.ctx, o.ns, refs[:2]); err != nil {
		t.Fatal(err)
	}
	got = o.rows()
	if len(got) != 3 || got[2].ObjectID != "ocorder/SO1" || got[2].Key == got[0].Key || got[2].Origin != domain.OntologyOriginLive {
		t.Fatalf("reinstatement: %+v", got)
	}
}

// A knowledge erasure re-derives the resolutions it touched: an entity whose
// resolution changed gets an event; the erased subject does not.
func TestPg_A8_D1_KnowledgeErasureEmitsForChangedEntities(t *testing.T) {
	o := newOceNS(t, "oce-kerase")
	ks := NewPgKnowledgeStore(o.pool, nil)
	at := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	put := func(entity, ref string, vals ...domain.StatementValue) {
		t.Helper()
		if _, _, err := ks.PutItem(o.ctx, domain.KnowledgeItem{NamespaceID: o.ns, Kind: "ocnote", EntityID: entity, AssertedBy: "user:ayse",
			AssertedAt: at, SourceRef: ref, Values: vals}); err != nil {
			t.Fatal(err)
		}
	}
	put("ocnote/N1", "n1", domain.StatementValue{Predicate: "about", Type: "entity", EntityRef: "ocperson/P1"})
	put("ocperson/P1", "p1", domain.StatementValue{Predicate: "status", Type: "text", Text: "x"})
	o.clearOutbox()
	if _, err := ks.EraseItems(o.ctx, o.ns, "ocnote", domain.KnowledgeErasure{Entities: []string{"ocperson/P1"}, ValueEntityRef: "ocperson/P1"}); err != nil {
		t.Fatal(err)
	}
	got := o.rows()
	if len(got) != 1 || got[0].ObjectID != "ocnote/N1" || props(got[0]) != "about" || got[0].LogicalSource != domain.OntologySourceKnowledge {
		t.Fatalf("knowledge erasure: %+v, want one event for ocnote/N1 and none for the erased subject", got)
	}
	// Erasing again finds nothing: no event.
	if _, err := ks.EraseItems(o.ctx, o.ns, "ocnote", domain.KnowledgeErasure{Entities: []string{"ocperson/P1"}, ValueEntityRef: "ocperson/P1"}); err != nil {
		t.Fatal(err)
	}
	if n := len(o.rows()); n != 1 {
		t.Errorf("a repeated erasure added events: %d", n)
	}
}

// An evidence erasure (ADR-0137) emits for the objects its erased typed rows
// described, never for an entity the request erases by name.
func TestPg_A8_D1_EvidenceErasureEmitsForDescribedObjects(t *testing.T) {
	a, ks, er, ctx := newErasureStore(t)
	seedLifecycleDoc(t, a, ks, ctx, "lctest-oce", "lctest-a", erasureSecret, "dg-oce", 1)
	seedErasureEvidence(t, a, ctx, "lctest-oce")
	ev := string(fixtureEvidenceID("lctest-oce-ev"))
	for _, ent := range []string{"lcorder/O1", "lcperson/P1"} {
		execSQL(t, a, ctx, `INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_text, occurred_at, evidence_id, base_ref)
			VALUES ('lctest-oce', $1, 'status', 'text', 'x', now(), evidence_id_key($2), $3)`, ent, ev, "lctest-oce-"+ent)
	}
	t.Cleanup(func() {
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM observations WHERE namespace_id = 'lctest-oce'`)
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM ontology_change_outbox WHERE namespace_id = 'lctest-oce'`)
	})
	if _, err := er.Erase(ctx, erasureReq("lctest-op", domain.ErasureSelector{DocumentIDs: []string{"lctest-oce"},
		EntityRefs: []string{"lcperson/P1"}})); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	var got []domain.OntologyChangeEvent
	for _, e := range oceRows(t, a.pool, "lc") {
		if e.NamespaceID == "lctest-oce" {
			got = append(got, e)
		}
	}
	if len(got) != 1 || got[0].ObjectID != "lcorder/O1" || props(got[0]) != "status" || got[0].LogicalSource != "lctest-src" ||
		got[0].Origin != domain.OntologyOriginLive {
		t.Fatalf("evidence erasure: %+v, want one event for lcorder/O1 and none for the erased subject", got)
	}
}

// In one typed-row transaction an object gets one event: a retirement of the
// delivery's other rows adds its properties to the event the projector wrote
// for the object, and writes a new one only for an object nothing else named.
func TestPg_A8_D1_OneEventPerObjectPerTypedRowTransaction(t *testing.T) {
	o := newOceNS(t, "oce-merge")
	events := NewPgEventStore(o.pool, nil)
	ev := o.evidence("ingress:erp", "SO-9")
	at := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	var refs []string
	for _, w := range []struct{ entity, pred, ref string }{
		{"ocorder/SO9", "status", "so9/status@r1"}, {"ocorder/SO10", "qty", "so10/qty@r1"},
	} {
		if _, err := events.RecordObservation(o.ctx, domain.Observation{NamespaceID: o.ns, EntityID: w.entity, Predicate: w.pred,
			OccurredAt: at, EvidenceID: ev, SourceRef: w.ref, Value: domain.StatementValue{Predicate: w.pred, Type: "text", Text: "v"}}); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, w.ref)
	}
	o.clearOutbox()
	if err := events.InTypedRowTx(o.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if err := tx.RecordOntologyChanges(ctx, []domain.ObjectChange{{NamespaceID: o.ns, ObjectID: "ocorder/SO9", Properties: []string{"qty"},
			EvidenceID: ev, WriteKey: string(ev) + "@r2", Origin: domain.OntologyOriginRepair, EventTime: at}}); err != nil {
			return err
		}
		_, err := tx.RetireRows(domain.WithOntologyOrigin(ctx, domain.OntologyOriginRepair), o.ns, refs, domain.RetireSuperseded, "mapping_revision:2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got := o.rows()
	if len(got) != 2 {
		t.Fatalf("%d events, want one per object: %+v", len(got), got)
	}
	if got[0].ObjectID != "ocorder/SO9" || props(got[0]) != "qty,status" {
		t.Errorf("projector's event = %+v, want the retired status merged in", got[0])
	}
	if got[1].ObjectID != "ocorder/SO10" || props(got[1]) != "qty" || got[1].Origin != domain.OntologyOriginRepair {
		t.Errorf("retirement-only object = %+v", got[1])
	}
}
