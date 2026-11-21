package postgres

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// The knowledge query plane under typed absence (ADR-0161 revision 5 D6,
// ENG-2574), through the real store and plane: the point read returns no value
// when the winning row is a clear (per source: a source whose latest row is a
// clear holds no value; another source's value stands), for the unfenced and
// the fenced path alike; a clear the reader may not read removes nothing;
// aggregates skip cleared rows; history keeps them, marked as cleared.

const qpclrNS = "default" // the query plane reads the default namespace

type qpclrEnv struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	events *PgEventStore
	plane  *PgQueryPlane
	base   time.Time
	n      int
}

func newQPClrEnv(t *testing.T) *qpclrEnv {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	var migrated bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'observations' AND column_name = 'measurement')`).Scan(&migrated); err != nil || !migrated {
		t.Skipf("PG_TEST_DSN is not migrated (run `orchestrator migrate up` first): %v", err)
	}
	clean := func() {
		c := context.Background()
		for _, q := range []string{
			`DELETE FROM observations WHERE namespace_id = 'default' AND entity_id LIKE 'qpclr/%'`,
			`DELETE FROM entities WHERE id LIKE 'qpclr/%'`,
			`DELETE FROM evidence WHERE source_key LIKE 'qpclr-%'`,
		} {
			_, _ = pool.Exec(c, q) // best-effort cleanup of this test's rows
		}
	}
	clean()
	t.Cleanup(clean)
	events := NewPgEventStore(pool, nil)
	return &qpclrEnv{t: t, ctx: ctx, pool: pool, events: events,
		plane: NewPgQueryPlane(pool, events, nil, nil, nil, nil, nil),
		base:  time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)}
}

// write stores one row of entity.status from source with evidence tags tags,
// at base + hours; v nil writes a clear.
func (e *qpclrEnv) write(entity, source string, tags []string, hours int, v *string) {
	e.t.Helper()
	e.n++
	name := fmt.Sprintf("qpclr-%s-%d", source, e.n)
	ev := fixtureEvidenceID(name)
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		VALUES (evidence_id_key($1), $2, $3, $4, 'sha256:test', $5, '{}', now())`, string(ev), qpclrNS, source, name, tags); err != nil {
		e.t.Fatal(err)
	}
	val := domain.ClearedValue("status")
	if v != nil {
		val = domain.StatementValue{Predicate: "status", Type: "text", Text: *v}
	}
	if _, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: qpclrNS, EntityID: entity, Predicate: "status",
		Value: val, OccurredAt: e.base.Add(time.Duration(hours) * time.Hour), EvidenceID: ev,
		SourceRef: fmt.Sprintf("qpclr-%d@r1#1", e.n)}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *qpclrEnv) query(scope *domain.TagPredicate, q domain.KnowledgeQuery) []domain.QueryRow {
	e.t.Helper()
	res, err := e.plane.Query(e.ctx, q, scope)
	if err != nil {
		e.t.Fatalf("%s: %v", q.Kind, err)
	}
	return res.Rows
}

// point is the point read's value: "" for no row; "cleared" would mean the
// plane answered with a clear, which it must never do.
func (e *qpclrEnv) point(scope *domain.TagPredicate, entity string) string {
	e.t.Helper()
	rows := e.query(scope, domain.KnowledgeQuery{Kind: domain.QueryPoint, EntityID: entity, Predicate: "status"})
	switch len(rows) {
	case 0:
		return ""
	case 1:
		if rows[0]["value_type"] == domain.ValueTypeCleared {
			return "cleared"
		}
		s, _ := rows[0]["value_text"].(string)
		return s
	}
	e.t.Fatalf("point returned %d rows", len(rows))
	return ""
}

func (e *qpclrEnv) count(scope *domain.TagPredicate, entity string) float64 {
	e.t.Helper()
	rows := e.query(scope, domain.KnowledgeQuery{Kind: domain.QueryAggregate, EntityID: entity, Predicate: "status", Aggregate: "count"})
	if len(rows) != 1 {
		e.t.Fatalf("aggregate returned %d rows", len(rows))
	}
	v, _ := rows[0]["value"].(float64)
	return v
}

func strp(s string) *string { return &s }

var qpclrReader = &domain.TagPredicate{AnyOfClauses: [][]string{{"public"}}}

func TestPg_QueryPlane_ClearedRowsUnderThePerSourceRule(t *testing.T) {
	e := newQPClrEnv(t)
	pub := []string{"public"}
	o := "qpclr/o1"
	// Both views of the point read: the unfenced (the store's PointLookup)
	// and the fenced (the reader may read every row of o here).
	both := func(step, want string) {
		t.Helper()
		for name, scope := range map[string]*domain.TagPredicate{"unfenced": domain.ScopeMaintenance, "fenced": qpclrReader} {
			if got := e.point(scope, o); got != want {
				t.Fatalf("%s: %s point = %q, want %q", step, name, got, want)
			}
		}
	}
	e.write(o, "crm", pub, 0, strp("draft"))
	e.write(o, "erp", pub, 1, strp("open"))
	both("two sources", "open")
	// erp clears: its value is gone, crm's older value stands.
	e.write(o, "erp", pub, 2, nil)
	both("erp cleared", "draft")
	// crm clears too: no value at all — no row, never a cleared row.
	e.write(o, "crm", pub, 3, nil)
	both("every source cleared", "")
	// A later value wins over the clear again.
	e.write(o, "erp", pub, 4, strp("shipped"))
	both("erp set again", "shipped")

	// Aggregates skip cleared rows: three values, two clears.
	for name, scope := range map[string]*domain.TagPredicate{"unfenced": domain.ScopeMaintenance, "fenced": qpclrReader} {
		if got := e.count(scope, o); got != 3 {
			t.Fatalf("%s count = %v, want the 3 values (the 2 clears are not counted)", name, got)
		}
	}

	// History keeps the clears, marked as cleared and with no value.
	rows := e.query(qpclrReader, domain.KnowledgeQuery{Kind: domain.QueryHistory, EntityID: o, Predicate: "status",
		From: e.base.Add(-time.Hour), To: e.base.Add(24 * time.Hour)})
	var seq []string
	for _, r := range rows {
		if r["value_type"] == domain.ValueTypeCleared {
			if r["cleared"] != true {
				t.Fatalf("a cleared history row is not marked cleared: %v", r)
			}
			for _, k := range []string{"value_text", "value_number", "value_date", "value_entity_id", "value_decimal"} {
				if _, ok := r[k]; ok {
					t.Fatalf("a cleared history row carries %s: %v", k, r)
				}
			}
			seq = append(seq, "cleared")
			continue
		}
		s, _ := r["value_text"].(string)
		seq = append(seq, s)
	}
	if fmt.Sprint(seq) != "[draft open cleared cleared shipped]" {
		t.Fatalf("history = %v, want set, set, cleared, cleared, set", seq)
	}
}

// A clear the reader may not read removes nothing (ADR-0161 D6: fencing is
// unchanged, a hidden clear behaves as absent); a clear it may read does.
func TestPg_QueryPlane_HiddenClearRemovesNothing(t *testing.T) {
	e := newQPClrEnv(t)
	o := "qpclr/o2"
	e.write(o, "erp", []string{"public"}, 0, strp("open"))
	e.write(o, "erp", []string{"hr"}, 1, nil) // a clear only hr may read
	if got := e.point(domain.ScopeMaintenance, o); got != "" {
		t.Fatalf("unfenced point after the clear = %q, want no value", got)
	}
	if got := e.point(qpclrReader, o); got != "open" {
		t.Fatalf("the reader may not read the clear: point = %q, want the value it may read", got)
	}
	if got := e.count(qpclrReader, o); got != 1 {
		t.Fatalf("reader count = %v, want 1", got)
	}
	if got := e.count(domain.ScopeMaintenance, o); got != 1 {
		t.Fatalf("unfenced count = %v, want 1 (the clear is not counted)", got)
	}
}
