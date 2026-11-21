package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/ontologyevents"
)

// ADR-0168 I1, the Postgres write-path halves (M7-T2, ENG-2513): every
// evidence-backed write — typed rows (through the typed-row transaction the
// premium projector writes in), committed knowledge, an approval resolution,
// an action record transition — puts exactly one ontology change event per
// changed object into the outbox in the write's own transaction: a rolled-back
// write leaves none, a replay adds none.

func oceTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}

// oceRows reads the pending outbox rows whose object id starts with prefix.
func oceRows(t *testing.T, pool *pgxpool.Pool, prefix string) []domain.OntologyChangeEvent {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT event_key, namespace_id, object_id, kind, changed_properties,
		logical_source, origin, event_time, learned_at, decl_version
		FROM ontology_change_outbox WHERE object_id LIKE $1 || '%' ORDER BY id`, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []domain.OntologyChangeEvent
	for rows.Next() {
		var e domain.OntologyChangeEvent
		var origin string
		if err := rows.Scan(&e.Key, &e.NamespaceID, &e.ObjectID, &e.Kind, &e.ChangedProperties,
			&e.LogicalSource, &origin, &e.EventTime, &e.LearnedAt, &e.DeclVersion); err != nil {
			t.Fatal(err)
		}
		e.Origin = domain.OntologyOrigin(origin)
		out = append(out, e)
	}
	return out
}

func oceClean(t *testing.T, pool *pgxpool.Pool, prefix string, stmts ...string) {
	t.Helper()
	clean := func() {
		for _, q := range append([]string{`DELETE FROM ontology_change_outbox WHERE object_id LIKE $1 || '%'`}, stmts...) {
			if _, err := pool.Exec(context.Background(), q, prefix); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
}

func TestPg_A8_I1_TypedRowWriteEmitsOneEventPerChangedObject(t *testing.T) {
	pool, ctx := oceTestPool(t)
	ns := "oce-typed-" + uuid.NewString()[:8]
	clean := func() {
		for _, q := range []string{
			`DELETE FROM ontology_change_outbox WHERE namespace_id = $1`,
			`DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE namespace_id = $1)`,
			`DELETE FROM evidence WHERE namespace_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, ns); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)

	reg, err := domain.NewKindRegistry([]domain.KindSpec{{Kind: "ocorder", Predicates: map[string]domain.ValueSpec{
		"promised": {Type: "date"}, "qty": {Type: "number"},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := NewPgEventStore(pool, reg)
	evStore := NewPgEvidenceStore(pool)
	evID, _, err := evStore.Insert(ctx, domain.Evidence{NamespaceID: ns, SourceID: "ingress:odoo-sale-order", SourceKey: "SO-1",
		SourceRevision: "1", ContentHash: domain.CID("sha256:oce-" + ns), Classification: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	write := func(fail bool) error {
		return events.InTypedRowTx(ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
			for _, ob := range []domain.Observation{
				{NamespaceID: ns, EntityID: "ocorder/SO-1", Predicate: "qty", Value: domain.StatementValue{Type: "number", Number: 3}},
				{NamespaceID: ns, EntityID: "ocorder/SO-1", Predicate: "promised", Value: domain.StatementValue{Type: "date", Date: at.AddDate(0, 0, 5)}},
			} {
				ob.OccurredAt, ob.EvidenceID, ob.SourceRef = at, evID, "so-1/"+ob.Predicate+"@r1"
				ob.MappingRevision = 1
				if _, err := tx.RecordObservation(ctx, ob); err != nil {
					return err
				}
			}
			if err := tx.RecordOntologyChanges(ctx, []domain.ObjectChange{
				{NamespaceID: ns, ObjectID: "ocorder/SO-1", Properties: []string{"qty", "promised", "qty"}, EvidenceID: evID,
					WriteKey: string(evID) + "@r1", Origin: domain.OntologyOriginLive, EventTime: at},
				// An entity id with no kind stem is not an ontology object.
				{NamespaceID: ns, ObjectID: "nokind", Properties: []string{"x"}, EvidenceID: evID,
					WriteKey: string(evID) + "@r1", Origin: domain.OntologyOriginLive, EventTime: at},
			}); err != nil {
				return err
			}
			if fail {
				return errors.New("injected rollback")
			}
			return nil
		})
	}
	nsRows := func() []domain.OntologyChangeEvent {
		all := oceRows(t, pool, "")
		var out []domain.OntologyChangeEvent
		for _, e := range all {
			if e.NamespaceID == ns {
				out = append(out, e)
			}
		}
		return out
	}

	if err := write(true); err == nil {
		t.Fatal("injected rollback did not fail the write")
	}
	if got := nsRows(); len(got) != 0 {
		t.Fatalf("a rolled-back write left %d events, want 0", len(got))
	}
	if err := write(false); err != nil {
		t.Fatal(err)
	}
	got := nsRows()
	if len(got) != 1 {
		t.Fatalf("committed write: %d events, want exactly 1: %+v", len(got), got)
	}
	e := got[0]
	if e.ObjectID != "ocorder/SO-1" || e.Kind != "ocorder" || e.LogicalSource != "ingress:odoo-sale-order" ||
		e.Origin != domain.OntologyOriginLive || !e.EventTime.Equal(at) || e.LearnedAt.IsZero() || e.DeclVersion != reg.Version() {
		t.Errorf("event = %+v", e)
	}
	if len(e.ChangedProperties) != 2 || e.ChangedProperties[0] != "promised" || e.ChangedProperties[1] != "qty" {
		t.Errorf("changed properties = %v, want [promised qty]", e.ChangedProperties)
	}
	// The same delivery written again (a redelivery): the key absorbs it.
	if err := events.InTypedRowTx(ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		return tx.RecordOntologyChanges(ctx, []domain.ObjectChange{{NamespaceID: ns, ObjectID: "ocorder/SO-1",
			Properties: []string{"qty"}, EvidenceID: evID, WriteKey: string(evID) + "@r1", Origin: domain.OntologyOriginLive, EventTime: at}})
	}); err != nil {
		t.Fatal(err)
	}
	if got := nsRows(); len(got) != 1 {
		t.Errorf("a replayed write added events: %d, want 1", len(got))
	}
	// An origin outside {live, fill, repair} is refused and rolls the write back.
	err = events.InTypedRowTx(ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		return tx.RecordOntologyChanges(ctx, []domain.ObjectChange{{NamespaceID: ns, ObjectID: "ocorder/SO-2",
			EvidenceID: evID, WriteKey: "w2", Origin: "backfill", EventTime: at}})
	})
	if !errors.Is(err, domain.ErrOntologyEventInvalid) {
		t.Errorf("unknown origin: %v, want ErrOntologyEventInvalid", err)
	}
}

func TestPg_A8_I1_CommittedKnowledgeEmitsAndAProposalDoesNot(t *testing.T) {
	pool, ctx := oceTestPool(t)
	prefix := "ocdecision/" + uuid.NewString()[:8]
	oceClean(t, pool, prefix,
		`DELETE FROM resolutions WHERE entity_id LIKE $1 || '%'`,
		`DELETE FROM knowledge_items WHERE entity_id LIKE $1 || '%'`)
	ks := NewPgKnowledgeStore(pool, nil)
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	put := func(ref string) {
		t.Helper()
		if _, _, err := ks.PutItem(ctx, domain.KnowledgeItem{Kind: "ocdecision", EntityID: prefix + "-1", AssertedBy: "user:ayse",
			AssertedAt: at, SourceRef: ref, Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "accepted"}}}); err != nil {
			t.Fatal(err)
		}
	}
	put(domain.KnowledgeProposalSourceRefPrefix + prefix)
	if got := oceRows(t, pool, prefix); len(got) != 0 {
		t.Fatalf("a proposal candidate emitted %d events, want 0", len(got))
	}
	put(domain.KnowledgeCommitSourceRefPrefix + prefix)
	put(domain.KnowledgeCommitSourceRefPrefix + prefix) // replay
	got := oceRows(t, pool, prefix)
	if len(got) != 1 {
		t.Fatalf("committed item: %d events, want 1", len(got))
	}
	if e := got[0]; e.Kind != "ocdecision" || e.LogicalSource != domain.OntologySourceKnowledge || e.Origin != domain.OntologyOriginLive ||
		len(e.ChangedProperties) != 1 || e.ChangedProperties[0] != "status" || !e.EventTime.Equal(at) {
		t.Errorf("event = %+v", e)
	}
}

func TestPg_A8_I1_ApprovalResolutionEmitsOnceForTheWinner(t *testing.T) {
	pool, ctx := oceTestPool(t)
	id := "oce-appr-" + uuid.NewString()[:8]
	oceClean(t, pool, id, `DELETE FROM approvals WHERE id LIKE $1 || '%'`)
	st := NewPgApprovalStore(pool)
	if !st.Ready(ctx) {
		t.Skip("approvals tables missing")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.PutApproval(ctx, domain.ApprovalItem{ID: id, NaturalKey: id, ToolName: "oce-tool", State: domain.ApprovalPending, RaisedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	won, err := st.ResolveApproval(ctx, domain.ApprovalItem{ID: id, State: domain.ApprovalApproved, ResolvedAt: now, ResolvedBy: "ayse"})
	if err != nil || !won {
		t.Fatalf("resolve = %v, %v", won, err)
	}
	if won, err := st.ResolveApproval(ctx, domain.ApprovalItem{ID: id, State: domain.ApprovalDenied, ResolvedAt: now}); err != nil || won {
		t.Fatalf("second resolve = %v, %v (want lost)", won, err)
	}
	got := oceRows(t, pool, id)
	if len(got) != 1 {
		t.Fatalf("approval resolution: %d events, want 1", len(got))
	}
	if e := got[0]; e.Kind != domain.OntologyKindApproval || e.LogicalSource != domain.OntologySourceApprovals ||
		e.ObjectID != id || len(e.ChangedProperties) != 1 || e.ChangedProperties[0] != "state" {
		t.Errorf("event = %+v", e)
	}
}

func TestPg_A8_I1_ActionRecordTransitionsEmitOnePerState(t *testing.T) {
	pool, ctx := oceTestPool(t)
	key := "oce-act-" + uuid.NewString()[:8]
	oceClean(t, pool, key, `DELETE FROM action_records WHERE key LIKE $1 || '%'`)
	st := NewPgActionRecordStore(pool)
	if !st.Ready(ctx) {
		t.Skip("action_records missing")
	}
	// Recorded approved (ADR-0169 D5: a standing authorization passes through
	// approved; there is no proposed → dispatched).
	if _, _, err := st.Record(ctx, domain.DurableAction{Key: key, Tool: "erp.update", State: domain.ActionStateApproved}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Record(ctx, domain.DurableAction{Key: key, Tool: "erp.update", State: domain.ActionStateApproved}); err != nil { // replay
		t.Fatal(err)
	}
	if _, err := st.Advance(ctx, key, domain.ActionStateDispatched, domain.ActionUpdate{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Advance(ctx, key, domain.ActionStateDispatched, domain.ActionUpdate{Error: "retry"}); err != nil { // re-dispatch
		t.Fatal(err)
	}
	got := oceRows(t, pool, key)
	if len(got) != 2 {
		t.Fatalf("action record: %d events, want 2 (approved, dispatched): %+v", len(got), got)
	}
	for _, e := range got {
		if e.Kind != domain.OntologyKindAction || e.LogicalSource != domain.OntologySourceActions || e.ObjectID != key {
			t.Errorf("event = %+v", e)
		}
	}
}

// recordingReceiver is a durable signal receiver that records what it got
// and can refuse.
type recordingReceiver struct {
	mu      sync.Mutex
	got     []domain.Signal
	refuseN int
}

func (r *recordingReceiver) OnSignal(ctx context.Context, s domain.Signal) error {
	_, err := r.OnSignalDurable(ctx, s)
	return err
}

func (r *recordingReceiver) OnSignalDurable(_ context.Context, s domain.Signal) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuseN > 0 {
		r.refuseN--
		return 0, errors.New("journal unavailable")
	}
	r.got = append(r.got, s)
	return uint64(len(r.got)), nil
}

// End to end through the real outbox and the real relay: the events of an
// approval resolution and an action record reach the receiver in write
// order on their ontology streams, and leave the outbox; a refused delivery
// keeps them pending and in order.
func TestPg_A8_I1_RelayDeliversTheOutboxInOrderAndDrainsIt(t *testing.T) {
	pool, ctx := oceTestPool(t)
	key := "oce-relay-" + uuid.NewString()[:8]
	oceClean(t, pool, key, `DELETE FROM action_records WHERE key LIKE $1 || '%'`)
	// The relay drains the whole table; start from an empty one so the
	// assertions see only this test's rows.
	if _, err := pool.Exec(ctx, `DELETE FROM ontology_change_outbox`); err != nil {
		t.Fatal(err)
	}
	st := NewPgActionRecordStore(pool)
	// Recorded approved (ADR-0169 D5: no proposed → dispatched).
	approved, _, err := st.Record(ctx, domain.DurableAction{Key: key, Tool: "erp.update", State: domain.ActionStateApproved})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Advance(ctx, key, domain.ActionStateDispatched, domain.ActionUpdate{}); err != nil {
		t.Fatal(err)
	}
	rec := &recordingReceiver{refuseN: 1}
	relay, err := ontologyevents.NewRelay(NewPgOntologyOutbox(pool), rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := relay.DrainUntilIdle(ctx); n != 0 {
		t.Fatalf("a refused first delivery delivered %d", n)
	}
	if got := oceRows(t, pool, key); len(got) != 2 {
		t.Fatalf("after a refused delivery %d rows pending, want 2", len(got))
	}
	if n := relay.DrainUntilIdle(ctx); n != 2 {
		t.Fatalf("delivered %d, want 2", n)
	}
	if got := oceRows(t, pool, key); len(got) != 0 {
		t.Fatalf("%d rows left after delivery, want 0", len(got))
	}
	want := domain.OntologyStreamID(domain.OntologyKindAction, domain.OntologySourceActions)
	if len(rec.got) != 2 || rec.got[0].StreamID != want || rec.got[1].StreamID != want {
		t.Fatalf("signals = %+v, want two on %s", rec.got, want)
	}
	if rec.got[0].Payload[domain.OntologyPayloadObject] != key {
		t.Errorf("payload = %v", rec.got[0].Payload)
	}
	// Order: approved before dispatched (the keys are per state; an entry into
	// the ADR-0169 D5 loop states also carries the previous updated_at).
	if rec.got[0].Payload[domain.OntologyPayloadKey] != domain.OntologyEventKey("action", key, "approved") ||
		rec.got[1].Payload[domain.OntologyPayloadKey] != domain.OntologyEventKey("action", key, "dispatched",
			approved.UpdatedAt.UTC().Format(time.RFC3339Nano)) {
		t.Errorf("delivery order = %v then %v", rec.got[0].Payload[domain.OntologyPayloadKey], rec.got[1].Payload[domain.OntologyPayloadKey])
	}
}
