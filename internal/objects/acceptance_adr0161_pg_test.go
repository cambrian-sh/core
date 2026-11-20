package objects_test

// ADR-0161 acceptance tests for the object model that need real Postgres
// (M1-T1, ENG-2318). Pending ones skip naming their M1 ticket; with
// CAMBRIAN_ACCEPTANCE_RED=1 they run on and fail on the missing behaviour.
// They use this package's pgPool / newEnv (state_pg_test.go) once the
// behaviour exists, so they run under `make test-pg` and pgtestgate.

import (
	"os"
	"reflect"
	"testing"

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
func TestPg_A1_R1_AsOfEqualsReplayForRandomHistories(t *testing.T) {
	m1PendingPg(t, "ENG-2328 (M1-T9) + ENG-2322 (M1-T3) + ENG-2336 (M1-T12)",
		"no as-of reads, no retirement interval log, no erased-input reporting")
	if _, ok := reflect.TypeOf(domain.ObjectsQuery{}).FieldByName("AsOf"); !ok {
		t.Fatal("ADR-0161 R1: domain.ObjectsQuery has no AsOf")
	}
	// Intended (rapid.Check, ~100 histories of 5-40 operations, each run in its
	// own namespace through newEnv and the REAL stores):
	//   generator ops: deliver(key, rev, value, eventAt, learnedAt) incl. late
	//   (eventAt < previous); edit (new source rev); delete (tombstone evidence +
	//   RetireRows source_deleted); repair (mapping rev+1, atomic promotion);
	//   rollback (ReinstateRows old rev, retire new); restore-after-delete
	//   (ENG-1006 path); link confirm/retract; erase (ADR-0137 Eraser).
	//   The model is a pure Go replay kept by the test: per op it records
	//   applied_at (wall clock read back from the row), retirement intervals and
	//   tombstone learned times.
	//   For sampled T across the history (every op boundary +-1µs):
	//     GetObject(as_of{T, observed}) == replayObserved(model, T)
	//       (rows applied by T, learned by T, no retirement interval covers T)
	//     GetObject(as_of{T, reconstructed}) == replayReconstructed(model, T)
	//       (current mapping revisions, learned by T, source_deleted by tombstone
	//        learned_at <= T, superseded as of now)
	//     ListObjects(as_of{T, view}, bound = entity set of the history) agrees
	//     with GetObject per entity;
	//     an erased input appears in both answers as "erased", never as a value.
}

// I8 Batched point-in-time read: for 10k (entity, T) pairs with different T,
// results equal 10k individual as-of point reads in both views; a request over
// the size limit is refused or paged; hidden rows behave as absent (D6,
// ADR-0161 revision 4).
func TestPg_A1_I8_BatchedPointInTimeReadEqualsPointReads(t *testing.T) {
	m1PendingPg(t, "ENG-2328 (M1-T9)", "no batched point-in-time read (and no as-of point read to compare with)")
	if _, ok := reflect.TypeOf(domain.ObjectsQuery{}).FieldByName("AsOf"); !ok {
		t.Fatal("ADR-0161 I8: no as-of reads exist")
	}
	// Intended (newEnv, real stores): a history over 2,000 objects with edits,
	// retirements, repairs, link confirm/retract and events with roles; 10,000
	// (entity, T) pairs with T drawn per pair across the history.
	//   For view in {observed, reconstructed}:
	//     batch := BatchAsOf(pairs, view, scope)  (paged at the declared limit)
	//     for each pair p: batch[p] == GetObject(p.entity, as_of{p.T, view})
	//       — properties, confirmed links and event windows by role, and window
	//       summaries computed by the one summary implementation.
	//   Over the size limit: limit+1 pairs in one call -> refused naming the
	//   limit, or answered as pages whose union equals the point reads (no pair
	//   lost or duplicated across pages; page tokens bind the pair set and view).
	//   Access: with a scope that cannot read some rows, batch == point reads
	//   under that scope == reads of a world without those rows (no count,
	//   link or summary point reveals a hidden row).
}

// A1 For every new read (as-of in both views, event-time windows, series reads
// and window summaries, measurement context, characteristic evaluations,
// coverage, freshness alternatives, decimal values, query results): a person
// without access gets exactly what they would get if the hidden rows did not
// exist (D6 fences) [F7]. A property or class closed to the person by policy as
// a whole may be reported as closed (ADR-0163 D3); hidden rows never are.
func TestPg_A1_A1_NewReadsHideRowsAsIfAbsent(t *testing.T) {
	m1PendingPg(t, "ENG-2328 (M1-T9) + ENG-2329 (M1-T10) + ENG-2325 (M1-T7) + ENG-2327 (M1-T8) + ENG-2326 (M1-T13) + ENG-2323 (M1-T5)",
		"none of the new reads exist yet")
	// Intended differential (pattern of TestPg_ListObjectsEqualsBruteForceFromHistory):
	//   world W = random rows, each with evidence tags from {public, hr, finance}
	//   and optional row classification; W' = W minus every row the reader
	//   (scope {public}) cannot read, written into a second namespace.
	//   For every read R in {GetObject as_of observed/reconstructed, ListObjects
	//   as_of with each bound kind, event-window read, series read last-X and
	//   last-N, window summary (avg,min,max,count,sum,slope,last), measurement
	//   context on an observation, characteristic evaluations, coverage of
	//   (source, kind, property), freshness verdict + alternatives, decimal
	//   values and sums, ObjectsQuery groups/metrics}:
	//     R(W, reader) == R(W', reader)   byte-for-byte after namespace renaming
	//   Existence: an object whose only rows are hidden is ErrObjectNotFound in W
	//   exactly as a never-minted id in W' (ADR-0128 D12 over fenced candidates,
	//   never the current row's vis_classes).
	//   A property closed by policy as a whole may answer "closed"; a hidden row
	//   never changes a count, a summary's point count or coverage.
}
