package postgres

// Acceptance test of ADR-0169 (operations brain actions, accepted 2026-11-21,
// rev 2295) for the core Postgres ActionRecord store: I1, the extended state set
// stored forward only (D5, amends ADR-0154 D3). Written before the feature code
// (M8-T1, ENG-2526). The other ADR-0169 tests are listed in
// domain/acceptance_adr0169_test.go.
//
// Pending: skips naming M8-T3; with CAMBRIAN_ACCEPTANCE_RED=1 it fails naming
// the missing behaviour (the state check of migration 0046 admits the ADR-0154
// set only).

import (
	"os"
	"testing"
)

const a9T3 = "ENG-2528 (M8-T3 extended ActionRecord lifecycle in core, with migration)"

// I1 The extended state set is stored in the core ActionRecord store, forward
// only, deterministic key unchanged (ADR-0154 D2) (D5).
func TestPg_A9_I1_ExtendedStateSetStoredForwardOnly(t *testing.T) {
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") != "1" {
		t.Skipf("pending %s: the stored state check admits the ADR-0154 D3 set only", a9T3)
	}
	// Intended (scratch database, the real adapter): a record walks
	// proposed → approved → dispatched → ambiguous → reconciling → accepted
	// → applied_with_changes → compensation_needed and each state is stored;
	// a backward move (accepted → dispatched) is refused by the store; the
	// key is the same deterministic key throughout and one row exists per
	// action; a pre-migration row in a legacy state still reads.
	t.Fatal("ADR-0169 I1: extended state set not stored (no migration of the state check)")
}
