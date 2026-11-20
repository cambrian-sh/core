package postgres

// ADR-0161 acceptance tests of the event store (typed-row clocks, retirement log,
// measurement context, migration) against real Postgres — written before the
// feature code (M1-T1, ENG-2318). Pending tests skip naming their M1 ticket;
// with CAMBRIAN_ACCEPTANCE_RED=1 they run on and fail on the missing behaviour.
// U13 has a real body against today's store: it fails in RED mode because a
// re-retirement overwrites the first retirement interval.
//
// The file name sorts before migration_guard_test.go on purpose (that test drops
// and recreates the public schema), like evidence_value_identity_pg_test.go,
// whose fixture (newValueIdentityFixture) U13 reuses.

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

func m1Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

func m1RequireField(t *testing.T, v any, name string) {
	t.Helper()
	if _, ok := reflect.TypeOf(v).FieldByName(name); !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
}

// U13 The retirement log: retire -> reinstate -> re-retire keeps both
// intervals; the observed predicate "no retirement interval covers T" is
// evaluated correctly at every boundary (D5) [F1].
func TestPg_A1_U13_RetirementLogKeepsEveryInterval(t *testing.T) {
	m1Pending(t, "ENG-2322 (M1-T3)", "typed_row_retirements is one row per source_ref, overwritten on re-retire (event_store.go RetireRows)")
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/order-u13"
	ev := f.evidenceRow(t, "SO-U13", "rev-a")
	ref := viPrefix + ":SO-U13:" + entity + ":ship_days@r1#rev-a"
	f.observe(t, ev, ref, entity, 7, domain.TimeBasisEvent)

	step := func(what string, fn func() (int, error)) time.Time {
		t.Helper()
		var before time.Time
		if err := f.pool.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if n, err := fn(); err != nil || n != 1 {
			t.Fatalf("%s = %d, %v", what, n, err)
		}
		return before
	}
	r1 := step("retire", func() (int, error) {
		return f.events.RetireRows(f.ctx, "default", []string{ref}, domain.RetireSuperseded, "mapping_revision:2")
	})
	i1 := step("reinstate", func() (int, error) { return f.events.ReinstateRows(f.ctx, "default", []string{ref}) })
	r2 := step("re-retire", func() (int, error) {
		return f.events.RetireRows(f.ctx, "default", []string{ref}, domain.RetireSourceDeleted, "ev-tomb-u13")
	})

	// Both retirement intervals must be recoverable: [r1, i1) and [r2, open).
	// Today the store keeps ONE row per (namespace, source_ref) and the
	// re-retire overwrites retired_at, so the first interval is lost. M1-T3
	// replaces this read with the append-only log's (it must still find both).
	rows, err := f.pool.Query(f.ctx, `SELECT retired_at FROM typed_row_retirements
		WHERE namespace_id = 'default' AND source_ref = $1 ORDER BY retired_at`, ref)
	if err != nil {
		t.Fatal(err)
	}
	var starts []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			t.Fatal(err)
		}
		starts = append(starts, at)
	}
	rows.Close()
	if len(starts) != 2 || starts[0].Before(r1) || !starts[0].Before(i1) || starts[1].Before(r2) {
		t.Fatalf("retirement intervals recorded = %v; want two starting at/after %v and %v (first interval before reinstatement %v)",
			starts, r1, r2, i1)
	}
	// Boundary semantics (observed view, once T9's as-of read exists):
	//   T just before r1 -> counted; T == retire time -> not counted (interval is
	//   [retired, reinstated)); T == reinstate time -> counted again; T between
	//   i1 and r2 -> counted; T == re-retire time and after -> not counted.
}

// I3 Measurement context saved and filterable ("all by gauge G7") (D4).
func TestPg_A1_I3_MeasurementContextSavedAndFilterable(t *testing.T) {
	m1Pending(t, "ENG-2325 (M1-T7)", "no measurement-context column on observations")
	m1RequireField(t, domain.Observation{}, "Measurement")
	// Intended: RecordObservation x3 with Measurement{Instrument: "gauge/G7", N: 5,
	// Spread: 0.01, Statistic: "mean"} on two and gauge/G9 on one; read back via
	// History -> each row's context equal to what was written; a history /
	// series read filtered by instrument gauge/G7 returns exactly the two;
	// an invalid context (N: 0) is refused by RecordObservation with the reason.
}

// I6 Migration on a pre-migration database: existing rows get their clocks by
// background backfill; unknowns are recorded as unknown, not guessed; legacy
// @r<n> source refs parse; existing retirements become log entries; existing
// declared numbers keep working sum/avg (D11) [F9, F10].
func TestPg_A1_I6_MigrationBackfillsClocksWithoutGuessing(t *testing.T) {
	m1Pending(t, "ENG-2319 (M1-T2) + ENG-2322 (M1-T3) + ENG-2320 (M1-T4)", "no D5 columns, no backfill, no retirement log")
	for _, f := range []string{"MappingRevision", "SourceRevision", "Unit", "LearnedAt", "AppliedAt"} {
		m1RequireField(t, domain.Observation{}, f)
	}
	// Intended (pgscratch scratch database migrated to the version BEFORE the
	// M1-T2 migration, seeded through the stores of that schema):
	//   rows: ref "x:K1:e:p@r3#rev-9" (current form), ref "x:K2:e:p@r2" (legacy
	//   @r<n>), one observation whose evidence row is gone (learned_at unknown),
	//   one retired then reinstated ref, one retired ref; a kind with a declared
	//   number property.
	//   migrate to HEAD; run the background backfill to completion in batches of
	//   2 (resumable: stop after the first batch, restart, finish).
	//   want: mapping_revision 3 / source_revision "rev-9"; legacy 2 / "" (unknown);
	//   learned_at = evidence.received_at where evidence exists, NULL (unknown)
	//   otherwise; applied_at = created_at; the reinstated ref has log entries
	//   retire+reinstate, the retired one retire; the declared number is
	//   aggregation additive and ObjectsQuery sum/avg on it still succeeds.
}

// X1 A crash between evidence and typed-row write leaves no row without its
// clocks; a retry creates nothing new.
func TestPg_A1_X1_CrashBetweenEvidenceAndRowLeavesNoClocklessRow(t *testing.T) {
	m1Pending(t, "ENG-2319 (M1-T2)", "observations carry no typed clocks (learned_at, mapping_revision, source_revision)")
	m1RequireField(t, domain.Observation{}, "LearnedAt")
	// Intended: evidence row inserted; RecordObservation called with a ctx
	// cancelled mid-transaction (and, separately, a pgx failpoint that aborts
	// after the INSERT) -> no observation row exists; retry the delivery ->
	// exactly one row, with learned_at = evidence.received_at, applied_at set,
	// mapping_revision and source_revision set; a second retry inserts nothing
	// (value identity). SELECT count(*) FROM observations WHERE learned_at IS NULL
	// AND created_at > test start = 0.
}
