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
	"os"
	"testing"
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
	a8Pending(t, a8T2, "no ontology change event type")
	// Intended: a domain type (proposed name OntologyChangeEvent) with object
	// id, kind, changed property names, logical source name, origin in
	// exactly {live, fill, repair}, event time, learned time and declaration
	// version; an unknown origin is refused by its validator; emission sits
	// in the same transaction as the write (outbox), so a rolled-back write
	// leaves no event and a committed write exactly one.
	t.Fatal("ADR-0168 I1: no ontology change event in core")
}
