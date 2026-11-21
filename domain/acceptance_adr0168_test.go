package domain

// Acceptance tests of ADR-0168 (operations brain monitors and Today, accepted
// 2026-11-21, rev 2274) that belong to core — the ontology change event of D1,
// a simple addition to the existing evidence-backed writes. Written before the
// feature code (M7-T1, ENG-2512; working procedure: tests written and agreed
// before code). Each test's name carries its acceptance-test ID (TestA8_<ID>_...).
// Z1 is excluded (milestone M-full-loops-on-the-new-world).
//
// Where the rest is: the ontology trigger and per-object ordering (I2, I3) in
// premium pipeline/acceptance_adr0168_test.go; the monitor layer in premium
// monitors/acceptance_adr0168_test.go; the Today queue in premium
// today/acceptance_adr0168_test.go; S1 and B1 as harness entries in
// cambrian-benchmarks src/cambrian_bench/opsbrain_acceptance_a8.py.
//
// A pending test skips naming the M7 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails naming the missing behaviour.
// Names of new things are proposals the build tickets may change; the
// assertions are the contract.

import (
	"errors"
	"os"
	"testing"
	"time"
)

const a8T2 = "ENG-2513 (M7-T2 ontology change events through an outbox, ontology trigger)"

func a8Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// I1 (core half) Every evidence-backed write (ingest, committed knowledge,
// approval resolution, action record transition) emits one ontology change event
// with the object, kind, changed properties, logical source name and origin
// (live, fill, repair) (D1). The Postgres write-path halves are added by M7-T2
// next to each writer; this test pins the event shape and origin vocabulary.
func TestA8_I1_OntologyChangeEventShape(t *testing.T) {
	// The Postgres write-path halves (one event per changed object, in the
	// write's transaction, for typed rows, committed knowledge, approval
	// resolution and action records) are TestPg_A8_I1_* in
	// internal/infrastructure/postgres/ontology_outbox_pg_test.go.
	at := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	ev := OntologyChangeEvent{
		Key: OntologyEventKey("typed_row", "default", "ev_x@r1", "order/SO-1"), NamespaceID: "default",
		ObjectID: "order/SO-1", Kind: "order", ChangedProperties: []string{"promised_date"},
		LogicalSource: "ingress:odoo-sale-order", Origin: OntologyOriginLive,
		EventTime: at, LearnedAt: at.Add(time.Second), DeclVersion: 7,
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("a complete event is refused: %v", err)
	}
	// The origin vocabulary is exactly {live, fill, repair}.
	for _, o := range []OntologyOrigin{OntologyOriginLive, OntologyOriginFill, OntologyOriginRepair} {
		e := ev
		e.Origin = o
		if err := e.Validate(); err != nil {
			t.Errorf("origin %q refused: %v", o, err)
		}
	}
	for _, o := range []OntologyOrigin{"", "backfill", "replay", "LIVE"} {
		e := ev
		e.Origin = o
		if err := e.Validate(); !errors.Is(err, ErrOntologyEventInvalid) {
			t.Errorf("origin %q: %v, want ErrOntologyEventInvalid", o, err)
		}
	}
	// Object, kind, logical source, key and event time are required.
	for name, mut := range map[string]func(*OntologyChangeEvent){
		"object": func(e *OntologyChangeEvent) { e.ObjectID = "" },
		"kind":   func(e *OntologyChangeEvent) { e.Kind = "" },
		"kind/":  func(e *OntologyChangeEvent) { e.Kind = "order/x" },
		"source": func(e *OntologyChangeEvent) { e.LogicalSource = "" },
		"key":    func(e *OntologyChangeEvent) { e.Key = "" },
		"time":   func(e *OntologyChangeEvent) { e.EventTime = time.Time{} },
	} {
		e := ev
		mut(&e)
		if err := e.Validate(); !errors.Is(err, ErrOntologyEventInvalid) {
			t.Errorf("missing %s: %v, want ErrOntologyEventInvalid", name, err)
		}
	}
	// On the bus: the stream names the kind and the logical source, the
	// payload carries the object, kind, changed properties (names only),
	// logical source, origin and both clocks, and the timestamp is the
	// learned time (a redelivery is the same signal).
	sig := ev.Signal()
	if sig.StreamID != "ontology/order/ingress:odoo-sale-order" {
		t.Errorf("stream = %q", sig.StreamID)
	}
	if OntologyStreamID("order", "") != "ontology/order/*" {
		t.Errorf("any-source stream = %q, want the prefix pattern", OntologyStreamID("order", ""))
	}
	p := sig.Payload
	if p[OntologyPayloadObject] != "order/SO-1" || p[OntologyPayloadKind] != "order" || p[OntologyPayloadSource] != "ingress:odoo-sale-order" ||
		p[OntologyPayloadOrigin] != "live" || p[OntologyPayloadEventTime] != at.Format(time.RFC3339Nano) ||
		p[OntologyPayloadDeclVersion] != int64(7) || p[OntologyPayloadKey] != ev.Key {
		t.Errorf("payload = %v", p)
	}
	if props, ok := p[OntologyPayloadProperties].([]any); !ok || len(props) != 1 || props[0] != "promised_date" {
		t.Errorf("changed properties = %v", p[OntologyPayloadProperties])
	}
	if !sig.Timestamp.Equal(ev.LearnedAt) {
		t.Errorf("timestamp = %v, want the learned time", sig.Timestamp)
	}
	// The key is deterministic (a retried write is the same event).
	if OntologyEventKey("a", "b") != OntologyEventKey("a", "b") || OntologyEventKey("a", "b") == OntologyEventKey("ab") {
		t.Error("event keys are not a deterministic function of their parts")
	}
}
