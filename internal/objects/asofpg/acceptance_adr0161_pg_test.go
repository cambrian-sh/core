package asofpg_test

// ADR-0161 acceptance tests for the object model that need real Postgres
// (M1-T1, ENG-2318). Pending ones skip naming their M1 ticket; with
// CAMBRIAN_ACCEPTANCE_RED=1 they run on and fail on the missing behaviour.
// They use this package's pgPool (helpers_test.go) and the as-of world
// (asof_pg_test.go), so they run under `make test-pg` and pgtestgate.

import (
	"context"
	"os"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
)

func m1PendingPg(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// R1 For random histories — late arrivals, edits, deletions, mapping repairs,
// repair rollbacks, reinstatements, restore-after-delete, link retractions and
// erasures — as_of(observed, T) equals a replay of what was applied and not
// retired at T; as_of(reconstructed, T) equals a replay of evidence received by
// T under current mappings, with deletions by tombstone learned time; erased
// inputs are reported as erased in both (D5, D6, D12) [F1, F6, F17].
//
// The history is written through the REAL stores (PgEventStore, PgLinkStore)
// and read through the REAL reader; the model (asof_r1_pg_test.go) is a pure Go
// replay sampled at op boundaries. The erasure case (M1-T12, ENG-2336) erases
// part of the evidence through the real ADR-0137 store and checks the
// erased-input report (asof_r1_erasure_pg_test.go).
//
// R1, I8 and A1 run in parallel (and R1's two cases beside each other): each
// owns its namespaces and its scratch schema (newAOEnv), and the models only
// reason about their own namespace's rows and clock boundaries (ENG-2444).
func TestPg_A1_R1_AsOfEqualsReplayForRandomHistories(t *testing.T) {
	t.Parallel()
	if _, ok := reflect.TypeOf(domain.ObjectsQuery{}).FieldByName("AsOf"); !ok {
		t.Fatal("ADR-0161 R1: domain.ObjectsQuery has no AsOf")
	}
	t.Run("history", func(t *testing.T) {
		t.Parallel()
		ns := "ao-r1"
		e := newAOEnv(t, ns)
		round := 0
		rapid.Check(t, func(rt *rapid.T) {
			round++
			runR1(rt, e, ns, round)
		})
	})
	t.Run("erasure", func(t *testing.T) {
		t.Parallel()
		ns := "ao-r1e"
		e := newAOEnv(t, ns)
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM typed_row_erasures WHERE namespace_id = $1`, ns) // best-effort cleanup of the test namespace
		})
		round := 0
		rapid.Check(t, func(rt *rapid.T) {
			round++
			runR1Erasure(rt, e, ns, round)
		})
	})
}

// I8 Batched point-in-time read: for 10k (entity, T) pairs with different T,
// results equal 10k individual as-of point reads in both views; a request over
// the size limit is refused or paged; hidden rows behave as absent (D6,
// ADR-0161 revision 4).
//
// A history over 2,000 objects (edits from two sources, retirements of both
// reasons, repairs, reinstatements, links confirmed and retracted, events with
// roles, series points; a fifth of the evidence hidden from the reader);
// 10,000 pairs with T drawn per pair across it, paged at the declared page
// size. Hidden rows behaving as absent is pinned for every read by A1.
func TestPg_A1_I8_BatchedPointInTimeReadEqualsPointReads(t *testing.T) {
	t.Parallel()
	if _, ok := reflect.TypeOf(domain.ObjectsQuery{}).FieldByName("AsOf"); !ok {
		t.Fatal("ADR-0161 I8: no as-of reads exist")
	}
	if raceBuild {
		runI8(t, 500, 2500) // race_on_test.go: the full scale runs in plain (non -race) runs
		return
	}
	runI8(t, 2000, 10000)
}

// A1 For every new read (as-of in both views, event-time windows, series reads
// and window summaries, measurement context, characteristic evaluations,
// coverage, freshness alternatives, decimal values, query results): a person
// without access gets exactly what they would get if the hidden rows did not
// exist (D6 fences) [F7]. A property or class closed to the person by policy as
// a whole may be reported as closed (ADR-0163 D3); hidden rows never are.
//
// Differential: world W holds every row; W' (a second namespace) only the rows
// the reader may read, written op by op beside W. Every read of W as the
// reader equals the same read of W'. The reads other tickets own stay pending
// in their own subtests.
func TestPg_A1_A1_NewReadsHideRowsAsIfAbsent(t *testing.T) {
	t.Parallel()
	// The as-of reads (M1-T9) with freshness verdicts and fresher alternatives
	// (M1-T10: aoorder.status declares a freshness, so every compared answer
	// carries its stale flag, age and alternatives).
	t.Run("as-of reads (M1-T9) and freshness (M1-T10)", func(t *testing.T) {
		e := newAOEnv(t, "ao-a1-w", "ao-a1-v")
		round, seen := 0, 0
		rapid.Check(t, func(rt *rapid.T) {
			round++
			seen += runA1(rt, e, round)
		})
		if seen == 0 {
			t.Fatal("no object was ever visible to the reader: the differential compared nothing")
		}
	})
	for _, p := range []struct{ name, ticket, missing string }{
		{"measurement context", "ENG-2325 (M1-T7)", "no measurement context on observations yet"},
		{"characteristic evaluations", "ENG-2327 (M1-T8)", "no characteristic evaluations yet"},
		{"coverage reads", "ENG-2326 (M1-T13)", "no coverage read for a reader yet"},
		{"decimal values and sums", "ENG-2323 (M1-T5)", "no decimal value type yet"},
	} {
		t.Run(p.name, func(t *testing.T) {
			m1PendingPg(t, p.ticket, p.missing)
			t.Fatalf("ADR-0161 A1: %s", p.missing)
		})
	}
}
