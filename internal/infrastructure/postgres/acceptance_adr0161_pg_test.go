package postgres

// ADR-0161 acceptance tests of the event store (typed-row clocks, retirement log,
// measurement context, migration) against real Postgres — written before the
// feature code (M1-T1, ENG-2318). Pending tests skip naming their M1 ticket;
// with CAMBRIAN_ACCEPTANCE_RED=1 they run on and fail on the missing behaviour.
// U13 runs against the append-only retirement log (M1-T3, ENG-2322).
//
// The file name sorts before migration_guard_test.go on purpose (that test drops
// and recreates the public schema), like evidence_value_identity_pg_test.go,
// whose fixture (newValueIdentityFixture) U13 reuses.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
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
	// Idempotent calls append nothing: retiring a retired ref, reinstating
	// nothing.
	if n, err := f.events.RetireRows(f.ctx, "default", []string{ref}, domain.RetireSuperseded, "mapping_revision:3"); err != nil || n != 0 {
		t.Fatalf("retiring a retired ref = %d, %v; want 0", n, err)
	}

	// Both retirement intervals are recoverable from the append-only log:
	// [r1, i1) and [r2, open). (Before M1-T3 the store kept one row per ref and
	// the re-retire overwrote retired_at, losing the first interval.)
	type entry struct {
		kind, reason, by string
		at               time.Time
	}
	rows, err := f.pool.Query(f.ctx, `SELECT kind, reason, retired_by, at FROM typed_row_retirement_log l
		WHERE namespace_id = 'default' AND `+retirementRefSQL("l")+` = $1 ORDER BY at, id`, ref)
	if err != nil {
		t.Fatal(err)
	}
	var log []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.kind, &e.reason, &e.by, &e.at); err != nil {
			t.Fatal(err)
		}
		log = append(log, e)
	}
	rows.Close()
	if len(log) != 3 ||
		log[0].kind != "retire" || log[0].reason != domain.RetireSuperseded || log[0].by != "mapping_revision:2" ||
		log[1].kind != "reinstate" || log[1].reason != domain.RetireSuperseded ||
		log[2].kind != "retire" || log[2].reason != domain.RetireSourceDeleted || log[2].by != "ev-tomb-u13" ||
		log[0].at.Before(r1) || !log[0].at.Before(i1) || log[1].at.Before(i1) || !log[1].at.Before(r2) || log[2].at.Before(r2) {
		t.Fatalf("retirement log = %+v; want retire(superseded) at/after %v, reinstate at/after %v, retire(source_deleted) at/after %v",
			log, r1, i1, r2)
	}
	// The current state derived from the log: one live retirement.
	if n := scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM typed_row_retirements r
		WHERE namespace_id = 'default' AND `+retirementRefSQL("r")+` = $1 AND reinstated_at IS NULL AND reason = 'source_deleted'`, ref); n != 1 {
		t.Fatalf("current retirement rows = %d, want the one live source_deleted retirement", n)
	}

	// The observed predicate at every boundary: intervals are [retire, reinstate).
	counted := func(at time.Time) bool {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM observations o
			WHERE o.namespace_id = 'default' AND `+refSQL("o")+` = $1`+objects.NotRetiredAt("o", "$2::timestamptz"),
			ref, at).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	us := time.Microsecond // Postgres timestamp resolution
	// Three separate transactions: their entries are apart by far more than
	// the resolution, so "just before" lies inside the previous span.
	if log[1].at.Sub(log[0].at) < 2*us || log[2].at.Sub(log[1].at) < 2*us {
		t.Fatalf("log entries too close to probe boundaries: %+v", log)
	}
	for _, c := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"just before the first retirement", log[0].at.Add(-us), true},
		{"at the first retirement", log[0].at, false},
		{"just before the reinstatement", log[1].at.Add(-us), false},
		{"at the reinstatement", log[1].at, true},
		{"just before the re-retirement", log[2].at.Add(-us), true},
		{"at the re-retirement", log[2].at, false},
		{"long after", log[2].at.Add(time.Hour), false},
	} {
		if got := counted(c.at); got != c.want {
			t.Errorf("%s (%v): counted = %v, want %v", c.name, c.at, got, c.want)
		}
	}
	// The predicate at now agrees with the derived current state (NotRetired).
	var nowCounted int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM observations o
		WHERE o.namespace_id = 'default' AND `+refSQL("o")+` = $1`+objects.NotRetired("o"), ref).Scan(&nowCounted); err != nil {
		t.Fatal(err)
	}
	if nowCounted != 0 || counted(time.Now().Add(time.Minute)) {
		t.Errorf("now: NotRetired counts %d, NotRetiredAt counts %v; both must say retired", nowCounted, counted(time.Now()))
	}
}

// I3 Measurement context saved and filterable ("all by gauge G7") (D4).
func TestPg_A1_I3_MeasurementContextSavedAndFilterable(t *testing.T) {
	m1RequireField(t, domain.Observation{}, "Measurement")
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/part-i3"
	ev := f.evidenceRow(t, "P-I3", "rev-a")
	g7 := domain.MeasurementContext{Instrument: "gauge/G7", N: 5, Spread: 0.01, Statistic: "mean",
		Window: time.Minute, Uncertainty: 0.004, UncertaintyKind: "expanded_k2"}
	g9 := domain.MeasurementContext{Instrument: "gauge/G9", N: 1, InstrumentStatus: "calibration/CAL-9"}
	write := func(i int, m *domain.MeasurementContext) error {
		_, err := f.events.RecordObservation(f.ctx, domain.Observation{
			NamespaceID: "default", EntityID: entity, Predicate: "diameter",
			Value: domain.StatementValue{Type: "number", Number: 25 + float64(i)/100}, OccurredAt: f.at.Add(time.Duration(i) * time.Minute),
			Confidence: 1, EvidenceID: ev, SourceRef: fmt.Sprintf("%s:P-I3:%s:diameter:%d", viPrefix, entity, i),
			TimeBasis: domain.TimeBasisEvent, Measurement: m,
		})
		return err
	}
	for i, m := range []*domain.MeasurementContext{&g7, &g9, &g7} {
		if err := write(i, m); err != nil {
			t.Fatalf("observation %d: %v", i, err)
		}
	}
	// An invalid context is refused with its reason, and nothing is stored.
	if err := write(3, &domain.MeasurementContext{N: 0}); err == nil || !errors.Is(err, domain.ErrMeasurementInvalid) ||
		!strings.Contains(err.Error(), "n must be > 0") {
		t.Fatalf("N: 0 = %v, want the measurement refusal naming n", err)
	}

	hist, err := f.events.History(f.ctx, "default", entity, "diameter", f.at.Add(-time.Hour), f.at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.MeasurementContext{g7, g9, g7}
	if len(hist) != len(want) {
		t.Fatalf("history = %d rows, want %d (the refused row must not be stored)", len(hist), len(want))
	}
	for i, ob := range hist {
		if ob.Measurement == nil || !reflect.DeepEqual(*ob.Measurement, want[i]) {
			t.Errorf("row %d measurement = %+v, want %+v", i, ob.Measurement, want[i])
		}
	}

	// The query plane's history filtered by instrument returns exactly the two
	// gauge/G7 rows, each carrying its context.
	rows := f.query(t, domain.KnowledgeQuery{Kind: domain.QueryHistory, EntityID: entity, Predicate: "diameter",
		From: f.at.Add(-time.Hour), To: f.at.Add(time.Hour), Instrument: "gauge/G7"})
	if len(rows) != 2 {
		t.Fatalf("history by gauge/G7 = %d rows %v, want 2", len(rows), rows)
	}
	for _, r := range rows {
		m, ok := r["measurement"].(*domain.MeasurementContext)
		if !ok || m.Instrument != "gauge/G7" || m.N != 5 || m.Statistic != "mean" {
			t.Errorf("row measurement = %#v, want gauge/G7 n=5 mean", r["measurement"])
		}
	}
	if rows := f.query(t, domain.KnowledgeQuery{Kind: domain.QueryPoint, EntityID: entity, Predicate: "diameter",
		Instrument: "gauge/G9"}); len(rows) != 1 || rows[0]["value_number"] != 25.01 {
		t.Errorf("point by gauge/G9 = %v, want the one G9 reading 25.01", rows)
	}
	// Refused on a shape that reads no observations.
	if err := (domain.KnowledgeQuery{Kind: domain.QueryEvents, EntityID: entity, Instrument: "gauge/G7"}).Validate(); err == nil {
		t.Error("instrument on an events query must be refused")
	}
}

// I6 Migration on a pre-migration database: existing rows get their clocks by
// background backfill; unknowns are recorded as unknown, not guessed; legacy
// @r<n> source refs parse; existing retirements become log entries; existing
// declared numbers keep working sum/avg (D11) [F9, F10].
//
// M1-T2 (ENG-2319) owns the clocks part, which runs here; the retirement-log
// part (M1-T3, ENG-2322) is a subtest applying the real 0070. The aggregation
// part (M1-T4) is a subtest still pending on its ticket.
func TestPg_A1_I6_MigrationBackfillsClocksWithoutGuessing(t *testing.T) {
	for _, f := range []string{"MappingRevision", "SourceRevision", "Unit", "LearnedAt", "AppliedAt", "SourceRecordedAt"} {
		m1RequireField(t, domain.Observation{}, f)
	}
	// A scratch schema holding the typed-row tables at their pre-0068 shape (the
	// real migration files, in order), seeded with raw SQL the way rows written
	// by an older binary look, then migrated with the real 0068.
	pool, ctx := pgscratch.Pool(t, "a1_i6_clock_backfill", pgscratch.Options{Migrations: []string{
		"0011_evidence.sql", "0012_knowledge_items.sql", "0014_events_observations.sql",
		"0015_evidence_parties.sql", "0016_entities_links.sql", "0037_value_identity.sql",
		"0040_ontology_declarations.sql", "0054_typed_row_classification.sql", "0065_evidence_derived_from.sql",
	}})
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	at := time.Date(2026, 3, 5, 10, 0, 0, 0, time.UTC)
	ingested1 := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	ingested2 := time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)
	exec(`INSERT INTO evidence (id, source_id, source_key, source_revision, content_hash, ingested_at)
		VALUES ('ev-1', 's', 'K1', 'rev-9', 'h1', $1), ('ev-2', 's', 'K2', '', 'h2', $2)`, ingested1, ingested2)
	type seed struct{ entity, ref, evidence string }
	seeds := []seed{
		{"e/1", "x:K1:e:p@r3#rev-9", "ev-1"}, // current form
		{"e/2", "x:K2:e:p@r2", "ev-2"},       // legacy @r<n>: source revision unknown
		{"e/3", "x:K3:e:p@r4#d3", "ev-gone"}, // its evidence row is gone: learned_at unknown
		{"e/4", "direct-ref", ""},            // a direct writer's ref, no evidence: all unknown
		{"e/5", "x:K5:e:p@r1#rev-5", "ev-1"}, // a fifth row, so batches of 2 take three steps
	}
	for _, s := range seeds {
		var evidence any
		if s.evidence != "" {
			evidence = s.evidence
		}
		exec(`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, evidence_id, source_ref)
			VALUES ($1, 'p', 'number', 1, $2, $3, $4)`, s.entity, at, evidence, s.ref)
	}
	exec(`INSERT INTO events (id, event_type, occurred_at, evidence_id, source_ref)
		VALUES ('evt-1', 'shipped', $1, 'ev-1', 'x:K1@r3#rev-9'), ('evt-2', 'shipped', $1, NULL, 'x:K2@r2')`, at)
	// Retirements as 0037 stores them, for the M1-T3 part below.
	exec(`INSERT INTO typed_row_retirements (source_ref, reason, retired_by, retired_at, reinstated_at) VALUES
		('x:K1:e:p@r3#rev-9', 'superseded', 'mapping_revision:4', $1, $2),
		('x:K2:e:p@r2', 'source_deleted', 'ev-tomb', $1, NULL)`, at.Add(time.Hour), at.Add(2*time.Hour))

	ddl, err := os.ReadFile(filepath.Join("..", "..", "migrate", "migrations", "0068_typed_row_clocks.sql"))
	if err != nil {
		t.Fatal(err)
	}
	exec(string(ddl))
	// 0071 (ADR-0161 D4) adds the measurement column the store's read columns
	// name; it changes no existing row.
	ddl, err = os.ReadFile(filepath.Join("..", "..", "migrate", "migrations", "0071_observation_measurement.sql"))
	if err != nil {
		t.Fatal(err)
	}
	exec(string(ddl))
	// 0072 (ADR-0161 D2) adds value_decimal, which the store's read columns
	// also name; it changes no existing row either.
	ddl, err = os.ReadFile(filepath.Join("..", "..", "migrate", "migrations", "0072_decimal_values.sql"))
	if err != nil {
		t.Fatal(err)
	}
	exec(string(ddl))

	// After the migration and before the backfill: every existing row is owed
	// its clocks and has none.
	for _, q := range []string{
		`SELECT count(*) FROM observations WHERE NOT clocks_backfill_pending OR mapping_revision IS NOT NULL OR learned_at IS NOT NULL`,
		`SELECT count(*) FROM events WHERE NOT clocks_backfill_pending OR mapping_revision IS NOT NULL OR learned_at IS NOT NULL`,
	} {
		if n := scalarInt(t, pool, ctx, q); n != 0 {
			t.Fatalf("%s = %d before the backfill, want 0", q, n)
		}
	}
	// A row written after the migration is complete at insert and never
	// pending; the backfill must leave it exactly as written.
	newLearned := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	exec(`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, evidence_id, source_ref,
			mapping_revision, source_revision, unit, learned_at)
		VALUES ('e/6', 'p', 'number', 1, $1, 'ev-2', 'x:K6:e:p@r7#n6', 7, 'n6', '', $2)`, at, newLearned)

	// Batches of 2, interrupted after the first: a fresh backfill (a restarted
	// kernel) resumes from the recorded cursor and finishes.
	first := NewPgTypedRowClockBackfill(pool, nil)
	first.BatchSize = 2
	step, err := first.Step(ctx, "observations")
	if err != nil {
		t.Fatal(err)
	}
	if step.Scanned != 2 || step.Filled != 2 || step.Done {
		t.Fatalf("first batch = %+v, want 2 scanned, 2 filled, not done", step)
	}
	if n := scalarInt(t, pool, ctx, `SELECT count(*) FROM observations WHERE clocks_backfill_pending`); n != 3 {
		t.Fatalf("pending after the first batch = %d, want 3", n)
	}
	restarted := NewPgTypedRowClockBackfill(pool, nil)
	restarted.BatchSize = 2
	if err := restarted.RunToCompletion(ctx); err != nil {
		t.Fatal(err)
	}

	type clocks struct {
		rev     *int32
		srcRev  *string
		learned *time.Time
		pending bool
	}
	read := func(q, key string) clocks {
		t.Helper()
		var c clocks
		if err := pool.QueryRow(ctx, q, key).Scan(&c.rev, &c.srcRev, &c.learned, &c.pending); err != nil {
			t.Fatalf("%s [%s]: %v", q, key, err)
		}
		return c
	}
	const obsQ = `SELECT mapping_revision, source_revision, learned_at, clocks_backfill_pending FROM observations WHERE entity_id = $1`
	const evtQ = `SELECT mapping_revision, source_revision, learned_at, clocks_backfill_pending FROM events WHERE id = $1`
	want := func(key string, got clocks, rev int32, srcRev string, learned time.Time) {
		t.Helper()
		if got.pending {
			t.Errorf("%s: still pending after the backfill", key)
		}
		if (rev == 0) != (got.rev == nil) || (got.rev != nil && *got.rev != rev) {
			t.Errorf("%s: mapping_revision = %v, want %d (0 = NULL, unknown)", key, deref(got.rev), rev)
		}
		if (srcRev == "") != (got.srcRev == nil) || (got.srcRev != nil && *got.srcRev != srcRev) {
			t.Errorf("%s: source_revision = %v, want %q (\"\" = NULL, unknown)", key, deref(got.srcRev), srcRev)
		}
		if learned.IsZero() != (got.learned == nil) || (got.learned != nil && !got.learned.Equal(learned)) {
			t.Errorf("%s: learned_at = %v, want %v (zero = NULL, unknown)", key, deref(got.learned), learned)
		}
	}
	want("e/1", read(obsQ, "e/1"), 3, "rev-9", ingested1)
	want("e/2", read(obsQ, "e/2"), 2, "", ingested2)
	want("e/3", read(obsQ, "e/3"), 4, "d3", time.Time{})
	want("e/4", read(obsQ, "e/4"), 0, "", time.Time{})
	want("e/5", read(obsQ, "e/5"), 1, "rev-5", ingested1)
	want("e/6 (new row)", read(obsQ, "e/6"), 7, "n6", newLearned)
	want("evt-1", read(evtQ, "evt-1"), 3, "rev-9", ingested1)
	want("evt-2", read(evtQ, "evt-2"), 2, "", time.Time{})

	// applied_at is created_at, through the store's own read columns. This
	// scratch schema predates ADR-0147 D17's identity parts (0078-0080), so the
	// identity columns are read from source_ref as a whole base; only the
	// clocks are checked here.
	// It predates 0092's logical_source too (ENG-2651), read as NULL.
	preD17Columns := strings.Replace(observationColumns, "base_ref, source_revision_key", "source_ref, NULL::bytea", 1)
	preD17Columns = strings.Replace(preD17Columns, ", logical_source", ", NULL::text", 1)
	for _, s := range seeds {
		ob, err := scanObservation(pool.QueryRow(ctx, `SELECT `+preD17Columns+` FROM observations WHERE entity_id = $1`, s.entity))
		if err != nil {
			t.Fatal(err)
		}
		var created time.Time
		if err := pool.QueryRow(ctx, `SELECT created_at FROM observations WHERE entity_id = $1`, s.entity).Scan(&created); err != nil {
			t.Fatal(err)
		}
		if !ob.AppliedAt.Equal(created) || ob.AppliedAt.IsZero() {
			t.Errorf("%s: AppliedAt = %v, want created_at %v", s.entity, ob.AppliedAt, created)
		}
		if ob.Unit != "" || !ob.SourceRecordedAt.IsZero() {
			t.Errorf("%s: unit %q / source_recorded_at %v on a pre-migration row, want unknown", s.entity, ob.Unit, ob.SourceRecordedAt)
		}
	}
	var unitNull int
	if unitNull = scalarInt(t, pool, ctx, `SELECT count(*) FROM observations WHERE unit IS NULL`); unitNull != len(seeds) {
		t.Errorf("observations with unit NULL (unknown) = %d, want the %d pre-migration rows", unitNull, len(seeds))
	}

	// The cursor recorded the end; a later boot finds it and walks nothing.
	for table, filled := range map[string]int{"observations": len(seeds), "events": 2} {
		var rowsDone int
		var doneAt *time.Time
		if err := pool.QueryRow(ctx, `SELECT rows_done, done_at FROM typed_row_clock_backfill WHERE table_name = $1`, table).
			Scan(&rowsDone, &doneAt); err != nil {
			t.Fatal(err)
		}
		if rowsDone != filled || doneAt == nil {
			t.Errorf("%s progress = %d rows, done_at %v; want %d rows and done", table, rowsDone, doneAt, filled)
		}
		again, err := restarted.Step(ctx, table)
		if err != nil {
			t.Fatal(err)
		}
		if !again.Done || again.Finished || again.Scanned != 0 {
			t.Errorf("%s: a step after the end = %+v, want done without walking", table, again)
		}
	}

	t.Run("existing retirements become log entries (M1-T3)", func(t *testing.T) {
		ddl, err := os.ReadFile(filepath.Join("..", "..", "migrate", "migrations", "0070_typed_row_retirement_log.sql"))
		if err != nil {
			t.Fatal(err)
		}
		exec(string(ddl))
		type entry struct {
			kind, reason, by string
			at               time.Time
		}
		logOf := func(ref string) []entry {
			t.Helper()
			rows, err := pool.Query(ctx, `SELECT kind, reason, retired_by, at FROM typed_row_retirement_log
				WHERE namespace_id = 'default' AND source_ref = $1 ORDER BY at, id`, ref)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []entry
			for rows.Next() {
				var e entry
				if err := rows.Scan(&e.kind, &e.reason, &e.by, &e.at); err != nil {
					t.Fatal(err)
				}
				out = append(out, e)
			}
			return out
		}
		is := func(e entry, kind, reason, by string, when time.Time) bool {
			return e.kind == kind && e.reason == reason && e.by == by && e.at.Equal(when)
		}
		reinstated := logOf("x:K1:e:p@r3#rev-9")
		if len(reinstated) != 2 ||
			!is(reinstated[0], "retire", "superseded", "mapping_revision:4", at.Add(time.Hour)) ||
			!is(reinstated[1], "reinstate", "superseded", "mapping_revision:4", at.Add(2*time.Hour)) {
			t.Errorf("the reinstated ref's log = %+v, want retire at %v then reinstate at %v", reinstated, at.Add(time.Hour), at.Add(2*time.Hour))
		}
		retired := logOf("x:K2:e:p@r2")
		if len(retired) != 1 || !is(retired[0], "retire", "source_deleted", "ev-tomb", at.Add(time.Hour)) {
			t.Errorf("the retired ref's log = %+v, want one retire at %v", retired, at.Add(time.Hour))
		}
	})
	t.Run("existing declared numbers stay additive (M1-T4)", func(t *testing.T) {
		// A declaration stored before ADR-0161 (0040's table, no aggregation key):
		// read back, its number is additive, and a namespace change restating the
		// kind keeps it so (StampNewNumberAggregation inherits the stored value),
		// while a number first declared now is non_additive. The D9 sum/avg
		// refusal that reads this is M1-T10's; the input it reads is fixed here.
		exec(`INSERT INTO ontology_declarations (version, namespace, declarations, author) VALUES
			(1, 'default', '{"kinds":[{"kind":"stock","table":true,"predicates":{"qty":{"type":"number"},"site":{"type":"text"}}}]}', 'boot')`)
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT declarations FROM ontology_declarations WHERE version = 1`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var legacy domain.OntologyDoc
		if err := json.Unmarshal(raw, &legacy); err != nil {
			t.Fatal(err)
		}
		reg, err := domain.NewKindRegistry(legacy.Kinds, nil)
		if err != nil {
			t.Fatal(err)
		}
		stock, _ := reg.Spec("stock")
		if a := stock.Predicates["qty"].EffectiveAggregation(); a.Class != domain.AggregationAdditive {
			t.Fatalf("a number declared before ADR-0161 reads aggregation %+v, want additive", a)
		}
		restated := legacy.Overlay(domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "stock", Table: true, Predicates: map[string]domain.ValueSpec{
			"qty": {Type: "number"}, "site": {Type: "text"}, "reserved": {Type: "number"}}}}})
		stamped := domain.StampNewNumberAggregation(legacy, restated)
		var preds map[string]domain.ValueSpec
		for _, k := range stamped.Kinds {
			if k.Kind == "stock" {
				preds = k.Predicates
			}
		}
		if preds["qty"].EffectiveAggregation().Class != domain.AggregationAdditive {
			t.Errorf("restating stock flipped the existing qty to %+v", preds["qty"].EffectiveAggregation())
		}
		if preds["reserved"].EffectiveAggregation().Class != domain.AggregationNonAdditive {
			t.Errorf("a number first declared after ADR-0161 = %+v, want non_additive", preds["reserved"].EffectiveAggregation())
		}
	})
}

// X1 A crash between evidence and typed-row write leaves no row without its
// clocks; a retry creates nothing new.
//
// Two crashes are injected with a trigger failpoint on the real tables: one
// aborts the transaction right AFTER the typed-row INSERT, the other holds the
// statement until the caller's context is cancelled mid-transaction. Neither
// may leave a row; the retried delivery writes exactly one row carrying every
// clock, and a second retry writes nothing (value identity).
//
// Condition: "Given a delivery whose processing crashed after the write, when
// the delivery is retried, then the store holds one record with the same id."
// The row's identity is its source_ref, rendered from its parts (ADR-0147 D17),
// so a retry after the committed write finds the same id and inserts nothing.
//
// Scenario: ENGINE-REQ-21 Retry makes no duplicate
func TestPg_A1_X1_CrashBetweenEvidenceAndRowLeavesNoClocklessRow(t *testing.T) {
	m1RequireField(t, domain.Observation{}, "LearnedAt")
	f := newValueIdentityFixture(t)
	var start time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&start); err != nil {
		t.Fatal(err)
	}
	arm := installTypedRowFailpoint(t, f.pool)

	ev := f.evidenceRow(t, "SO-X1", "rev-x1")
	var received time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT ingested_at FROM evidence WHERE id = evidence_id_key($1)`, string(ev)).Scan(&received); err != nil {
		t.Fatal(err)
	}
	const entity = "vi-l0/order-x1"
	obRef := viPrefix + ":SO-X1:" + entity + ":ship_days@r2#rev-x1"
	evRef := viPrefix + ":SO-X1@r2#rev-x1"
	clocks := domain.TypedRowClocks{MappingRevision: 2, SourceRevision: "rev-x1"}
	ob := domain.Observation{
		NamespaceID: "default", EntityID: entity, Predicate: "ship_days",
		Value: domain.StatementValue{Type: "number", Number: 4}, OccurredAt: f.at,
		Confidence: 1, EvidenceID: ev, SourceRef: obRef, TimeBasis: domain.TimeBasisEvent,
		TypedRowClocks: clocks,
	}
	evt := domain.Event{
		NamespaceID: "default", Type: "order_shipped", OccurredAt: f.at, EvidenceID: ev, SourceRef: evRef,
		Roles: []domain.EventRole{{Role: "order", EntityID: entity}}, TimeBasis: domain.TimeBasisEvent,
		TypedRowClocks: clocks,
	}
	rows := func() (int, int) {
		t.Helper()
		return scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM observations WHERE `+refSQL("observations")+` = $1`, obRef),
			scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM events WHERE `+refSQL("events")+` = $1`, evRef)
	}

	// Crash 1: the transaction aborts after the INSERT.
	arm(obRef, "fail")
	arm(evRef, "fail")
	if _, err := f.events.RecordObservation(f.ctx, ob); err == nil {
		t.Fatal("RecordObservation succeeded through the abort-after-insert failpoint")
	}
	if _, _, err := f.events.RecordEvent(f.ctx, evt); err == nil {
		t.Fatal("RecordEvent succeeded through the abort-after-insert failpoint")
	}
	if o, e := rows(); o != 0 || e != 0 {
		t.Fatalf("after abort-after-insert: %d observation / %d event rows, want none", o, e)
	}
	// Crash 2: the caller's context is cancelled while the transaction is open.
	arm(obRef, "sleep")
	arm(evRef, "sleep")
	cctx, cancel := context.WithTimeout(f.ctx, 300*time.Millisecond)
	_, oerr := f.events.RecordObservation(cctx, ob)
	cancel()
	cctx, cancel = context.WithTimeout(f.ctx, 300*time.Millisecond)
	_, _, eerr := f.events.RecordEvent(cctx, evt)
	cancel()
	if oerr == nil || eerr == nil {
		t.Fatalf("a write whose context was cancelled mid-transaction succeeded (observation %v, event %v)", oerr, eerr)
	}
	if o, e := rows(); o != 0 || e != 0 {
		t.Fatalf("after a cancelled transaction: %d observation / %d event rows, want none", o, e)
	}
	arm(obRef, "")
	arm(evRef, "")

	// The retried delivery: exactly one row each, every clock set.
	if ins, err := f.events.RecordObservation(f.ctx, ob); err != nil || !ins {
		t.Fatalf("retry observation: inserted=%v err=%v", ins, err)
	}
	if _, ins, err := f.events.RecordEvent(f.ctx, evt); err != nil || !ins {
		t.Fatalf("retry event: inserted=%v err=%v", ins, err)
	}
	hist, err := f.events.History(f.ctx, "default", entity, "ship_days", f.at.Add(-time.Hour), f.at.Add(time.Hour))
	if err != nil || len(hist) != 1 {
		t.Fatalf("history = %d rows, %v; want 1", len(hist), err)
	}
	evs, err := f.events.EventsForEntity(f.ctx, "default", entity, f.at.Add(-time.Hour), f.at.Add(time.Hour))
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %d, %v; want 1", len(evs), err)
	}
	for what, c := range map[string]domain.TypedRowClocks{"observation": hist[0].TypedRowClocks, "event": evs[0].TypedRowClocks} {
		if !c.LearnedAt.Equal(received) {
			t.Errorf("%s learned_at = %v, want the evidence's receipt time %v", what, c.LearnedAt, received)
		}
		if c.AppliedAt.Before(start) {
			t.Errorf("%s applied_at = %v, want the insert time (after %v)", what, c.AppliedAt, start)
		}
		if c.MappingRevision != 2 || c.SourceRevision != "rev-x1" {
			t.Errorf("%s mapping/source revision = %d / %q, want 2 / rev-x1", what, c.MappingRevision, c.SourceRevision)
		}
		if !c.SourceRecordedAt.IsZero() {
			t.Errorf("%s source_recorded_at = %v; the writer gave none, so it must stay empty", what, c.SourceRecordedAt)
		}
	}
	// A second retry inserts nothing.
	if ins, err := f.events.RecordObservation(f.ctx, ob); err != nil || ins {
		t.Fatalf("second retry observation: inserted=%v err=%v; want a no-op", ins, err)
	}
	if _, ins, err := f.events.RecordEvent(f.ctx, evt); err != nil || ins {
		t.Fatalf("second retry event: inserted=%v err=%v; want a no-op", ins, err)
	}
	if o, e := rows(); o != 1 || e != 1 {
		t.Fatalf("after the retries: %d observation / %d event rows, want 1 / 1", o, e)
	}
	for _, q := range []string{
		`SELECT count(*) FROM observations WHERE base_ref LIKE 'vi-l0%' AND created_at > $1 AND (learned_at IS NULL OR clocks_backfill_pending)`,
		`SELECT count(*) FROM events WHERE base_ref LIKE 'vi-l0%' AND created_at > $1 AND (learned_at IS NULL OR clocks_backfill_pending)`,
	} {
		if n := scalarInt(t, f.pool, f.ctx, q, start); n != 0 {
			t.Errorf("%s = %d, want 0 (no clockless row)", q, n)
		}
	}
}

// installTypedRowFailpoint adds an AFTER INSERT trigger on observations and
// events that, for a source_ref armed in x1_failpoint (the row's identity
// rendered from its parts, ADR-0147 D17), aborts the transaction
// ("fail") or holds it for five seconds ("sleep", so a caller's deadline
// cancels it mid-transaction). arm(ref, "") disarms. Removed on cleanup; any
// other ref passes untouched.
func installTypedRowFailpoint(t *testing.T, pool *pgxpool.Pool) (arm func(ref, mode string)) {
	t.Helper()
	ctx := context.Background()
	drop := func() {
		for _, q := range []string{
			`DROP TRIGGER IF EXISTS x1_failpoint_obs ON observations`,
			`DROP TRIGGER IF EXISTS x1_failpoint_evt ON events`,
			`DROP FUNCTION IF EXISTS x1_failpoint_fire()`,
			`DROP TABLE IF EXISTS x1_failpoint`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Logf("failpoint cleanup %q: %v", q, err)
			}
		}
	}
	drop()
	t.Cleanup(drop)
	for _, q := range []string{
		`CREATE TABLE x1_failpoint (source_ref TEXT PRIMARY KEY, mode TEXT NOT NULL)`,
		`CREATE FUNCTION x1_failpoint_fire() RETURNS trigger AS $$
		DECLARE m TEXT;
		BEGIN
			SELECT mode INTO m FROM x1_failpoint WHERE source_ref = ` + refSQL("NEW") + `;
			IF m = 'fail' THEN
				RAISE EXCEPTION 'x1 failpoint: abort after the insert of %', ` + refSQL("NEW") + `;
			ELSIF m = 'sleep' THEN
				PERFORM pg_sleep(5);
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER x1_failpoint_obs AFTER INSERT ON observations FOR EACH ROW EXECUTE FUNCTION x1_failpoint_fire()`,
		`CREATE TRIGGER x1_failpoint_evt AFTER INSERT ON events FOR EACH ROW EXECUTE FUNCTION x1_failpoint_fire()`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("install failpoint: %v", err)
		}
	}
	return func(ref, mode string) {
		t.Helper()
		var err error
		if mode == "" {
			_, err = pool.Exec(ctx, `DELETE FROM x1_failpoint WHERE source_ref = $1`, ref)
		} else {
			_, err = pool.Exec(ctx, `INSERT INTO x1_failpoint (source_ref, mode) VALUES ($1, $2)
				ON CONFLICT (source_ref) DO UPDATE SET mode = EXCLUDED.mode`, ref, mode)
		}
		if err != nil {
			t.Fatalf("arm failpoint %s=%q: %v", ref, mode, err)
		}
	}
}

func scalarInt(t *testing.T, pool *pgxpool.Pool, ctx context.Context, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
