package ontology

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
)

// ENG-1114 (owner decision 2026-11-24, option b): an Apply that makes an
// object table stale returns before the table is rebuilt; the rebuild is a
// background job with a persisted cursor; reads of changed properties are
// refused ("rebuilding, n of m") until it ends; the last Apply wins.

const rbKind = "rbjob"

func rbSeed() domain.OntologyDoc {
	d := seedDoc()
	d.Kinds = append(d.Kinds, domain.KindSpec{Kind: rbKind, Table: true,
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text"}}})
	return d
}

// rbEnv seeds n objects of rbKind in ns, each with a status, through the real
// store, on an ontology loaded with the background job (not started).
func rbEnv(t *testing.T, ns string, n int) (*pgxpool.Pool, context.Context, *Ontology) {
	t.Helper()
	pool, ctx := pgPool(t)
	cleanNamespace(t, pool, ns)
	clean := func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM observations WHERE namespace_id = $1`, ns)                             // test namespace
		_, _ = pool.Exec(bg, `DROP TABLE IF EXISTS `+objects.TableName(rbKind))                                  // test-only
		_, _ = pool.Exec(bg, `DELETE FROM object_table_builds WHERE table_name = $1`, objects.TableName(rbKind)) // test-only
		_, _ = pool.Exec(bg, `DELETE FROM object_table_rebuilds`)                                                // test-only: the scratch schema's jobs
	}
	clean()
	t.Cleanup(clean)
	o, err := Load(ctx, pool, rbSeed(), authorities(), WithBackgroundRebuilds())
	if err != nil {
		t.Fatal(err)
	}
	// The boot's own job (a new table) walks now, so the test starts from
	// a built table.
	if err := o.rebuildPending(ctx); err != nil {
		t.Fatal(err)
	}
	events := postgres.NewPgEventStore(pool, o)
	for i := 0; i < n; i++ {
		if _, err := events.RecordObservation(ctx, domain.Observation{NamespaceID: ns, EntityID: fmt.Sprintf("%s/R-%03d", rbKind, i),
			Predicate: "status", Value: domain.StatementValue{Type: "text", Text: fmt.Sprintf("s%d", i%3)},
			OccurredAt: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	return pool, ctx, o
}

func rbJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (objects.RebuildState, bool) {
	t.Helper()
	jobs, err := objects.PendingRebuilds(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Table == objects.TableName(rbKind) {
			return j, true
		}
	}
	return objects.RebuildState{}, false
}

func rbAddProps(props ...string) domain.OntologyDoc {
	preds := map[string]domain.ValueSpec{"status": {Type: "text"}}
	for _, p := range props {
		preds[p] = domain.ValueSpec{Type: "text"}
	}
	return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: rbKind, Table: true, Predicates: preds}}}
}

func TestPg_ENG1114_ApplyReturnsBeforeTheRebuildAndReadsWaitForIt(t *testing.T) {
	const ns, n = "rb-apply", 40
	pool, ctx, o := rbEnv(t, ns, n)
	reader := objects.NewReader(pool, o, o)
	scope := domain.ScopeMaintenance

	res, err := o.Apply(ctx, ns, rbAddProps("note"), "user:op", false)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %+v %v", res, err)
	}
	// Apply returned with the job recorded and nothing walked.
	job, ok := rbJob(t, ctx, pool)
	if !ok || strings.Join(job.Changed, ",") != "note" || job.Done != 0 {
		t.Fatalf("job after Apply = %+v (found %v); want one for %s naming note, nothing done", job, ok, objects.TableName(rbKind))
	}
	// Reads that do not touch the changed property answer.
	if _, err := reader.List(ctx, scope, domain.ObjectsQuery{Namespace: ns, Kind: rbKind, Fields: []string{"status"}, PageSize: 100}); err != nil {
		t.Fatalf("a list of an unchanged property while rebuilding: %v", err)
	}
	// Reads that do are refused, with the progress.
	for name, q := range map[string]domain.ObjectsQuery{
		"field":     {Namespace: ns, Kind: rbKind, Fields: []string{"note"}, PageSize: 100},
		"all":       {Namespace: ns, Kind: rbKind, PageSize: 100},
		"condition": {Namespace: ns, Kind: rbKind, Fields: []string{"status"}, PageSize: 100, Where: []domain.ObjectCondition{{Property: "note", Op: domain.ObjectOpIsNull}}},
	} {
		_, err := reader.List(ctx, scope, q)
		if !errors.Is(err, domain.ErrObjectsRebuilding) || !strings.Contains(err.Error(), "rebuilding, 0 of") {
			t.Errorf("%s list while rebuilding: %v; want ErrObjectsRebuilding naming the progress", name, err)
		}
	}
	if _, err := reader.Get(ctx, scope, ns, rbKind+"/R-001"); !errors.Is(err, domain.ErrObjectsRebuilding) {
		t.Errorf("GetObject of an object the walk has not reached: %v; want ErrObjectsRebuilding", err)
	}
	// As-of reads read history and are never refused.
	if _, err := reader.GetAsOf(ctx, scope, ns, rbKind+"/R-001", domain.ObjectAsOf{At: time.Now().Add(time.Minute), View: domain.ObjectViewObserved}); err != nil {
		t.Errorf("as-of read while rebuilding: %v", err)
	}

	// The background job walks it; the wait returns when it is done.
	rb := o.Rebuilds()
	rb.Start(ctx)
	defer rb.Stop()
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := o.WaitForRebuilds(wctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := rbJob(t, ctx, pool); ok {
		t.Fatal("the job is still recorded after the wait")
	}
	var built string
	if err := pool.QueryRow(ctx, `SELECT spec_hash FROM object_table_builds WHERE table_name = $1`, objects.TableName(rbKind)).Scan(&built); err != nil {
		t.Fatal(err)
	}
	if want := tableOf(t, o, rbKind).Hash; built != want {
		t.Fatalf("recorded fingerprint %s, want the new declarations' %s", built, want)
	}
	out, err := reader.List(ctx, scope, domain.ObjectsQuery{Namespace: ns, Kind: rbKind, PageSize: 100})
	if err != nil || len(out.Rows) != n {
		t.Fatalf("list after the rebuild: %d rows, %v; want %d", len(out.Rows), err, n)
	}
	if _, err := reader.Get(ctx, scope, ns, rbKind+"/R-001"); err != nil {
		t.Fatalf("GetObject after the rebuild: %v", err)
	}
}

// A walk that stopped resumes after its cursor; a later Apply resets the job
// (the last change wins) and a walk towards the earlier declarations stops.
func TestPg_ENG1114_ResumesFromItsCursorAndTheLastApplyWins(t *testing.T) {
	const ns, n = "rb-resume", 30
	pool, ctx, o := rbEnv(t, ns, n)
	if _, err := o.Apply(ctx, ns, rbAddProps("note"), "user:op", false); err != nil {
		t.Fatal(err)
	}
	first := tableOf(t, o, rbKind)

	// A later change while the first is pending: target, changed set and cursor.
	if _, err := pool.Exec(ctx, `UPDATE object_table_rebuilds SET cursor_ns = $1, cursor_entity = $2, done = 5
		WHERE table_name = $3`, ns, rbKind+"/R-004", first.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Apply(ctx, ns, rbAddProps("note", "zone"), "user:op", false); err != nil {
		t.Fatal(err)
	}
	second := tableOf(t, o, rbKind)
	job, _ := rbJob(t, ctx, pool)
	if job.TargetHash != second.Hash || strings.Join(job.Changed, ",") != "note,zone" || job.CursorEntity != "" || job.Done != 0 {
		t.Fatalf("job after a second Apply = %+v; want target %s, changed note+zone, cursor reset", job, second.Hash)
	}
	// A walk towards the first declarations is superseded and writes nothing.
	if _, err := objects.Rebuild(ctx, pool, o, first); !errors.Is(err, objects.ErrRebuildSuperseded) {
		t.Fatalf("a walk towards superseded declarations: %v; want ErrRebuildSuperseded", err)
	}

	// A walk that stopped after R-009: GetObject answers up to the cursor, and
	// the walk resumes after it.
	if _, err := pool.Exec(ctx, `UPDATE object_table_rebuilds SET cursor_ns = $1, cursor_entity = $2, done = 10
		WHERE table_name = $3`, ns, rbKind+"/R-009", second.Name); err != nil {
		t.Fatal(err)
	}
	reader := objects.NewReader(pool, o, o)
	if _, err := reader.Get(ctx, domain.ScopeMaintenance, ns, rbKind+"/R-009"); err != nil {
		t.Fatalf("GetObject of an object up to the cursor: %v", err)
	}
	if _, err := reader.Get(ctx, domain.ScopeMaintenance, ns, rbKind+"/R-010"); !errors.Is(err, domain.ErrObjectsRebuilding) ||
		!strings.Contains(err.Error(), "rebuilding, 10 of") {
		t.Fatalf("GetObject past the cursor: %v; want ErrObjectsRebuilding at 10 done", err)
	}
	// A restart: Load again keeps the job (same target) and its cursor.
	o2, err := Load(ctx, pool, rbSeed(), authorities(), WithBackgroundRebuilds())
	if err != nil {
		t.Fatal(err)
	}
	if job, _ := rbJob(t, ctx, pool); job.CursorEntity != rbKind+"/R-009" || job.Done != 10 || job.TargetHash != second.Hash {
		t.Fatalf("job after a restart = %+v; want the cursor kept", job)
	}
	// Every key this namespace and others hold under the table, after R-009.
	walked, err := objects.Rebuild(ctx, pool, o2, tableOf(t, o2, rbKind))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	rows, err := pool.Query(ctx, `SELECT DISTINCT namespace_id || '|' || entity_id FROM observations WHERE split_part(entity_id, '/', 1) = $1
		UNION SELECT namespace_id || '|' || entity_id FROM `+objects.TableName(rbKind), rbKind)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	sort.Strings(keys)
	after := 0
	for _, k := range keys {
		if k > ns+"|"+rbKind+"/R-009" {
			after++
		}
	}
	if walked != 10+after {
		t.Fatalf("resumed walk reports %d objects, want 10 done before + %d after the cursor", walked, after)
	}
	if _, ok := rbJob(t, ctx, pool); ok {
		t.Fatal("the job is still recorded after the walk")
	}
	if _, err := objects.NewReader(pool, o2, o2).List(ctx, domain.ScopeMaintenance,
		domain.ObjectsQuery{Namespace: ns, Kind: rbKind, Fields: []string{"zone"}, PageSize: 100}); err != nil {
		t.Fatalf("list of the new property after the walk: %v", err)
	}
}

// Without the background job (tools, tests) Apply walks before it returns,
// as before ENG-1114.
func TestPg_ENG1114_WithoutTheJobApplyRebuildsBeforeItReturns(t *testing.T) {
	pool, ctx := pgPool(t)
	const ns = "rb-inline"
	cleanNamespace(t, pool, ns)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DROP TABLE IF EXISTS `+objects.TableName(rbKind))                                  // test-only
		_, _ = pool.Exec(bg, `DELETE FROM object_table_builds WHERE table_name = $1`, objects.TableName(rbKind)) // test-only
	})
	o, err := Load(ctx, pool, rbSeed(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Apply(ctx, ns, rbAddProps("note"), "user:op", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := rbJob(t, ctx, pool); ok {
		t.Fatal("an inline Apply left its job behind")
	}
	if o.Rebuilds() != nil {
		t.Fatal("no background job without WithBackgroundRebuilds")
	}
}

func tableOf(t *testing.T, o *Ontology, kind string) objects.Table {
	t.Helper()
	for _, tb := range objects.PlanTables(o.cur.Load().snapshots()) {
		if tb.Kind == kind {
			return tb
		}
	}
	t.Fatalf("no table for %s", kind)
	return objects.Table{}
}
