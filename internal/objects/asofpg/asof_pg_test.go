package asofpg_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// Shared world of the ADR-0161 D6 as-of tests over real Postgres (R1, I8, A1):
// history written through the REAL stores, reads through the REAL reader.
// Time is sampled at op BOUNDARIES — the database clock read after an op
// commits — so a model knows exactly which rows were applied, retired or
// recorded by each sampled T without reading any clock column back.

const (
	aoOrder = "aoorder"
	aoCust  = "aocust"
	aoVerb  = "ao_placed_by"
)

func aoKinds() []domain.KindSpec {
	add := domain.Aggregation{Class: domain.AggregationAdditive}
	return []domain.KindSpec{
		{Kind: aoOrder, Table: true, Predicates: map[string]domain.ValueSpec{
			"status": {Type: "text", Freshness: "150ms"}, // goes stale between op boundaries: D9 verdicts and fresher alternatives join every as-of comparison (M1-T10)
			"qty":    {Type: "number"},
			"temp":   {Type: "number", Temporal: domain.TemporalSeries, Aggregation: &add},
		}},
		{Kind: aoCust, Table: true, Predicates: map[string]domain.ValueSpec{"segment": {Type: "text"}}},
	}
}

func aoRelations() []domain.RelationSpec {
	return []domain.RelationSpec{{Name: aoVerb, Family: domain.LinkFamilyRelation, FromKind: aoOrder, ToKind: aoCust,
		Cardinality: domain.CardinalityMany}}
}

type aoEnv struct {
	t        testing.TB
	ctx      context.Context
	pool     *pgxpool.Pool
	onto     *ontology.Ontology
	events   *postgres.PgEventStore
	links    *postgres.PgLinkStore
	reader   *objects.Reader
	clean    func(ns string)
	evSerial int
}

// newAOEnv loads the as-of tests' ontology and cleans every namespace in nss
// before and after the test. Its scratch schema is named after the first
// namespace, so tests on different namespaces can run in parallel.
func newAOEnv(t *testing.T, nss ...string) *aoEnv {
	t.Helper()
	return newAOEnvConns(t, readWorkers, nss...)
}

// newAOEnvConns is newAOEnv with a pool of conns connections.
func newAOEnvConns(t *testing.T, conns int32, nss ...string) *aoEnv {
	t.Helper()
	return newAOEnvDoc(t, conns, domain.OntologyDoc{Kinds: aoKinds(), Relations: aoRelations()},
		[]string{"objects_aoorder", "objects_aocust"}, nss...)
}

// newAOEnvDoc is newAOEnvConns over another ontology: tables are its typed
// object tables, cleaned per namespace with the shared history tables. A
// namespace's clean also removes its rounds' namespaces (roundNS).
func newAOEnvDoc(t *testing.T, conns int32, doc domain.OntologyDoc, tables []string, nss ...string) *aoEnv {
	t.Helper()
	pool, ctx := pgPoolIn(t, "asof_"+strings.ReplaceAll(nss[0], "-", "_")+"_test", conns)
	clean := func(ns string) {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE ` + inRounds + `)`,
			`DELETE FROM events WHERE ` + inRounds,
			`DELETE FROM links WHERE ` + inRounds,
			`DELETE FROM entities WHERE ` + inRounds,
			`DELETE FROM typed_row_retirement_log WHERE ` + inRounds,
			`DELETE FROM typed_row_retirements WHERE ` + inRounds,
			`DELETE FROM observations WHERE ` + inRounds,
			`DELETE FROM resolutions WHERE ` + inRounds,
			`DELETE FROM knowledge_items WHERE ` + inRounds,
			`DELETE FROM evidence WHERE ` + inRounds,
		} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of a test namespace (the table may not exist yet)
		}
		for _, tbl := range tables {
			_, _ = pool.Exec(bg, `DELETE FROM `+tbl+` WHERE `+inRounds, ns) // best-effort, as above
		}
	}
	for _, ns := range nss {
		clean(ns)
	}
	t.Cleanup(func() {
		for _, ns := range nss {
			clean(ns)
		}
	})
	o, err := ontology.Load(ctx, pool, doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &aoEnv{t: t, ctx: ctx, pool: pool, onto: o, events: postgres.NewPgEventStore(pool, o),
		links: postgres.NewPgLinkStore(pool, o), reader: objects.NewReader(pool, o, o), clean: clean}
}

// inRounds matches namespace $1 and every round namespace roundNS made from it.
const inRounds = `(namespace_id = $1 OR starts_with(namespace_id, $1 || '-r'))`

// roundNS is the namespace one rapid round of a randomized test writes into.
// Each round gets fresh namespaces, so rounds stay independent without
// wiping ~a dozen history tables before every round; the test's namespaces
// are cleaned once, before and after the test, together with all their
// rounds (aoEnv.clean, inRounds). ENG-2650: the per-round wipes were a
// large share of the as-of tests' run time.
func roundNS(base string, round int) string { return fmt.Sprintf("%s-r%d", base, round) }

// boundary is the database clock after everything before it committed.
func (e *aoEnv) boundary() time.Time {
	e.t.Helper()
	var at time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at.UTC()
}

// evidence writes an evidence row received (ingested) at learned.
// The stored id is fixtureEvidenceID(name); norm renders it back as name.
func (e *aoEnv) evidence(ns, name, source string, tags []string, learned time.Time) domain.EvidenceID {
	e.t.Helper()
	if tags == nil {
		tags = []string{}
	}
	id := fixtureEvidenceID(name)
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		VALUES (evidence_id_key($1),$2,$3,$6,'sha256:test',$4,'{}',$5) ON CONFLICT DO NOTHING`, string(id), ns, source, tags, learned, name); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *aoEnv) observe(ns, entity, pred string, v domain.StatementValue, at time.Time, ev domain.EvidenceID, ref string, rowTags []string) {
	e.t.Helper()
	v.Predicate = pred
	if _, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: pred,
		Value: v, OccurredAt: at, EvidenceID: ev, SourceRef: ref, Classification: rowTags}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aoEnv) retire(ns, ref, reason string) {
	e.t.Helper()
	if _, err := e.events.RetireRows(e.ctx, ns, []string{ref}, reason, "test"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aoEnv) reinstate(ns, ref string) {
	e.t.Helper()
	if _, err := e.events.ReinstateRows(e.ctx, ns, []string{ref}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aoEnv) link(ns, id, from, to string, ev domain.EvidenceID, ref string) {
	e.t.Helper()
	if _, err := e.links.PutLink(e.ctx, domain.Link{ID: id, NamespaceID: ns, FromRef: domain.EntityRef(from), ToRef: domain.EntityRef(to),
		Relation: aoVerb, State: domain.LinkStateConfirmed, Mechanism: domain.LinkMechanismRecord, SourceRef: ref,
		EvidenceID: ev, AssertedBy: "test", AssertedAt: time.Now().UTC()}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aoEnv) retractLink(ns, id string) {
	e.t.Helper()
	if err := e.links.RetractLink(e.ctx, ns, id, "test", "retracted"); err != nil {
		e.t.Fatal(err)
	}
}

// norm renders an as-of view for comparison across namespaces and reads:
// namespace and evidence/link id prefixes stripped, applied clocks (written
// per namespace at slightly different instants) and the updated time dropped.
func norm(v domain.ObjectView, prefix string) string {
	strip := func(s string) string { return strings.TrimPrefix(fixtureEvidenceName(s), prefix) }
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s kind=%s\n", v.EntityID, v.Kind)
	for _, p := range v.Properties {
		fmt.Fprintf(&sb, "P %s=%s src=%s at=%s ev=%s mrev=%d learned=%s conflict=%v preconn=%v stale=%v age=%s\n", p.Property, renderValue(p.Value), p.Source,
			p.At.Format(time.RFC3339Nano), strip(p.EvidenceID), p.MappingRevision, fmtTime(p.LearnedAt), p.Conflict, p.PreConnectionLastValue, p.Stale, p.Age)
		for _, a := range p.Alternatives {
			fmt.Fprintf(&sb, "  alt %s src=%s at=%s ev=%s\n", renderValue(a.Value), a.Source, a.At.Format(time.RFC3339Nano), strip(a.EvidenceID))
		}
	}
	links := append(append([]domain.ObjectLink{}, v.Aliases...), v.Links...)
	sort.Slice(links, func(i, j int) bool { return strip(links[i].LinkID) < strip(links[j].LinkID) })
	for _, l := range links {
		fmt.Fprintf(&sb, "L %s %s %s %s ev=%s\n", strip(l.LinkID), l.Relation, l.Direction, l.OtherRef, strip(l.EvidenceID))
	}
	for _, s := range v.Series {
		fmt.Fprintf(&sb, "S %s %s\n", s.Property, normSeries(s, prefix))
	}
	for _, x := range v.Timeline {
		fmt.Fprintf(&sb, "T %s %s %s %s ev=%s\n", x.Kind, x.At.Format(time.RFC3339Nano), x.Property, renderValue(x.Value), strip(x.EvidenceID))
	}
	return sb.String()
}

func normSeries(s domain.ObjectSeries, prefix string) string {
	var sb strings.Builder
	for _, p := range s.Points {
		fmt.Fprintf(&sb, "[%s@%s %s ev=%s]", renderValue(p.Value), p.At.Format(time.RFC3339Nano), p.Source, strings.TrimPrefix(fixtureEvidenceName(p.EvidenceID), prefix))
	}
	m := s.Summary
	f := func(x *float64) string {
		if x == nil {
			return "-"
		}
		return fmt.Sprintf("%.9g", *x)
	}
	fmt.Fprintf(&sb, " n=%d cov=%.6f first=%s last=%s avg=%s min=%s max=%s sum=%s slope=%s", m.Points, m.Coverage,
		fmtTime(m.First), fmtTime(m.Last), f(m.Avg), f(m.Min), f(m.Max), f(m.Sum), f(m.Slope))
	return sb.String()
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339Nano)
}
