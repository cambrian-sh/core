package postgres

// Acceptance test of ADR-0169 (operations brain actions, accepted 2026-11-21,
// rev 2295) for the core Postgres ActionRecord store: I1, the extended state set
// stored forward only (D5, amends ADR-0154 D3). Written before the feature code
// (M8-T1, ENG-2526); runs since M8-T3 (ENG-2528, migration 0088). The other
// ADR-0169 tests are listed in domain/acceptance_adr0169_test.go.

import (
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// I1 The extended state set is stored in the core ActionRecord store, forward
// only, deterministic key unchanged (ADR-0154 D2) (D5).
func TestPg_A9_I1_ExtendedStateSetStoredForwardOnly(t *testing.T) {
	st, ctx := newActionRecordStore(t)
	key := "pgact-" + domain.IdempotencyKey("run-a9", 1, "erp.expedite_order", []byte(`{"order":"SO-12"}`))
	if _, created, err := st.Record(ctx, domain.DurableAction{Key: key, Tool: "erp.expedite_order", RunID: "run-a9", StepIndex: 1}); err != nil || !created {
		t.Fatalf("Record: created=%v %v", created, err)
	}
	walk := func(to domain.ActionState, u domain.ActionUpdate) {
		t.Helper()
		got, err := st.Advance(ctx, key, to, u)
		if err != nil || got.State != to || got.Key != key {
			t.Fatalf("advance to %s: %+v %v", to, got, err)
		}
		var stored string
		if err := st.pool.QueryRow(ctx, `SELECT state FROM action_records WHERE key = $1`, key).Scan(&stored); err != nil || stored != string(to) {
			t.Fatalf("stored state %q (%v); want %s", stored, err, to)
		}
	}
	walk(domain.ActionStateApproved, domain.ActionUpdate{})
	walk(domain.ActionStateDispatched, domain.ActionUpdate{})
	walk(domain.ActionStateAmbiguous, domain.ActionUpdate{Error: "timeout after the write was sent"})
	// A retry from ambiguous never goes straight back to dispatched.
	if _, err := st.Advance(ctx, key, domain.ActionStateDispatched, domain.ActionUpdate{}); !errors.Is(err, domain.ErrActionTransition) {
		t.Fatalf("ambiguous → dispatched: %v; want ErrActionTransition", err)
	}
	walk(domain.ActionStateReconciling, domain.ActionUpdate{Error: "timeout after the write was sent"})
	walk(domain.ActionStateAccepted, domain.ActionUpdate{Result: &domain.ToolCallResponse{ResultJSON: []byte(`{"id":"SO-12"}`)}})
	// Backward is refused by the store, and nothing changes.
	if _, err := st.Advance(ctx, key, domain.ActionStateDispatched, domain.ActionUpdate{}); !errors.Is(err, domain.ErrActionTransition) {
		t.Fatalf("accepted → dispatched: %v; want ErrActionTransition", err)
	}
	walk(domain.ActionStateAppliedWithChanges, domain.ActionUpdate{})
	walk(domain.ActionStateCompensationNeeded, domain.ActionUpdate{})
	if _, err := st.Advance(ctx, key, domain.ActionStateConfirmed, domain.ActionUpdate{}); !errors.Is(err, domain.ErrActionTransition) {
		t.Fatalf("compensation_needed → confirmed: %v; want ErrActionTransition (terminal)", err)
	}
	final, err := st.Get(ctx, key)
	if err != nil || final.Result == nil || string(final.Result.ResultJSON) != `{"id":"SO-12"}` || final.Tool != "erp.expedite_order" {
		t.Fatalf("final record %+v %v", final, err)
	}
	var rows int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM action_records WHERE key = $1`, key).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d rows for the action (%v); want one", rows, err)
	}

	// The stored CHECK admits exactly the domain's state set.
	for _, s := range domain.ActionStates {
		if _, err := st.pool.Exec(ctx, `UPDATE action_records SET state = $2 WHERE key = $1`, key, string(s)); err != nil {
			t.Errorf("the state check refuses %s: %v", s, err)
		}
	}
	if _, err := st.pool.Exec(ctx, `UPDATE action_records SET state = 'bogus' WHERE key = $1`, key); err == nil {
		t.Error("the state check admitted an unknown state")
	}

	// A row an older binary left in an ADR-0154 state still reads.
	if _, err := st.pool.Exec(ctx, `INSERT INTO action_records (key, tool, state, error) VALUES ('pgact-legacy', 'erp.post', 'dispatched', 'upstream timeout')`); err != nil {
		t.Fatal(err)
	}
	if legacy, err := st.Get(ctx, "pgact-legacy"); err != nil || legacy.State != domain.ActionStateDispatched || legacy.Error != "upstream timeout" {
		t.Fatalf("legacy row %+v %v", legacy, err)
	}
}
