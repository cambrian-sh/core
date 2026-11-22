package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/records"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-2672 end to end in process: "what did we know on 21 November?" through
// company_records wired by the boot function over the real substrate, called
// through the real ToolExecutor.Execute. The order's promised date was changed
// three times on 20 November and loaded by a history fill on 22 November (the
// live case: Odoo's change log, recorded by the source, learned later). get
// with as_of reads the known view; get without it says its values are today's.
func TestPg_CompanyRecords_AsOfAPastDate(t *testing.T) {
	pgscratch.Migrated(t)
	pool, ctx := pgscratch.Pool(t, "company_records_asof_test", pgscratch.Options{Shadow: true, AsyncCommit: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	const kind, src = "eng2672_order", "eng2672-company-records-asof"
	clean := func() {
		c := context.WithoutCancel(ctx)
		for _, q := range []string{
			`DELETE FROM observations WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
			`DELETE FROM entities WHERE entity_id LIKE 'eng2672_order/%'`,
			`DELETE FROM evidence WHERE source_id = $1`,
		} {
			_, _ = pool.Exec(c, q, src) // best-effort cleanup of this test's rows
		}
	}
	clean()
	t.Cleanup(clean)
	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: kind, Table: true,
		Predicates: map[string]domain.ValueSpec{"commitment_date": {Type: "date"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := NewSubstrate(pool, o, o)

	learned := time.Date(2026, 11, 22, 7, 0, 0, 0, time.UTC) // the history fill
	order := kind + "/1"
	changes := []struct {
		rev      string
		recorded time.Time
		promised time.Time
	}{
		{"101", time.Date(2026, 11, 20, 15, 7, 57, 0, time.UTC), time.Date(2026, 1, 25, 17, 15, 0, 0, time.UTC)},
		{"102", time.Date(2026, 11, 20, 15, 7, 58, 0, time.UTC), time.Date(2026, 1, 28, 17, 15, 0, 0, time.UTC)},
		{"103", time.Date(2026, 11, 20, 15, 7, 59, 0, time.UTC), time.Date(2026, 2, 1, 17, 15, 0, 0, time.UTC)},
	}
	for _, c := range changes {
		ev, _, err := sub.Evidence.Insert(ctx, domain.Evidence{NamespaceID: "default", SourceID: src, SourceKey: "chg-" + c.rev,
			IngestedAt: learned, ContentHash: domain.CID("sha256:eng2672-" + c.rev), Classification: []string{"scope-orders"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sub.Events.RecordObservation(ctx, domain.Observation{NamespaceID: "default", EntityID: order,
			Predicate: "commitment_date", Value: domain.StatementValue{Type: "date", Date: c.promised}, OccurredAt: c.recorded,
			TypedRowClocks: domain.TypedRowClocks{SourceRecordedAt: c.recorded}, Confidence: 1, EvidenceID: ev,
			SourceRef: src + ":change_log:" + c.rev + "@r1#" + c.rev}); err != nil {
			t.Fatal(err)
		}
	}

	authorizer := personAuthorizer{byOwner: map[string]*domain.TagPredicate{
		"emp:REP-T": {AnyOfClauses: [][]string{{"scope-orders"}}},
		"anon:EXT":  {ForbiddenTags: []string{"scope-orders"}},
	}}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: domain.NewInMemoryToolRegistry(),
		Grants: domain.NewInMemoryGrantsStore(), Authz: authorizer}, domain.ToolExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &subnetwork.Server{ToolExecutor: te}
	wireCompanyRecords(config.DefaultConfig().Execution.Tools.CompanyRecords, srv, sub)
	run := func(owner, args string) (string, map[string]any) {
		t.Helper()
		out := te.Execute(domain.WithConversationOwner(ctx, owner), domain.ToolCallRequest{AgentID: "chat_agent",
			ToolName: records.ToolName, ArgsJSON: []byte(args)})
		if out.Denied || out.Error != "" {
			t.Fatalf("%s %s: denied=%v %s %s", owner, args, out.Denied, out.DenyReason, out.Error)
		}
		var m map[string]any
		if err := json.Unmarshal(out.ResultJSON, &m); err != nil {
			t.Fatal(err)
		}
		return string(out.ResultJSON), m
	}

	// On 21 November the source had recorded all three changes: Feb 1.
	body, m := run("emp:REP-T", `{"action":"get","id":"`+order+`","as_of":"2026-11-21"}`)
	if m["found"] != true || !strings.Contains(body, `"value":"2026-02-01T17:15:00Z"`) || !strings.Contains(body, `"view":"known"`) {
		t.Fatalf("as of 21 Nov: %s", body)
	}
	// Between the second and third change: Jan 28.
	if body, _ := run("emp:REP-T", `{"action":"get","id":"`+order+`","as_of":"2026-11-20T15:07:58Z"}`); !strings.Contains(body, `"value":"2026-01-28T17:15:00Z"`) {
		t.Errorf("as of the second change: %s", body)
	}
	// Before the first change the record had no value: not found, never today's value.
	if body, m := run("emp:REP-T", `{"action":"get","id":"`+order+`","as_of":"2026-11-19"}`); m["found"] != false || strings.Contains(body, "2026-02-01") {
		t.Errorf("as of 19 Nov: %s", body)
	}
	// Cambrian itself received nothing before the fill: observed on 21 Nov has no value.
	if body, m := run("emp:REP-T", `{"action":"get","id":"`+order+`","as_of":"2026-11-21","view":"observed"}`); m["found"] != false {
		t.Errorf("observed as of 21 Nov: %s", body)
	}
	// Today's value says it is today's.
	if body, m := run("emp:REP-T", `{"action":"get","id":"`+order+`"}`); m["found"] != true ||
		!strings.HasPrefix(m["values_as_of"].(string), "today") || !strings.Contains(body, `"changed_at":"2026-11-20T15:07:59Z"`) {
		t.Errorf("current: %s", body)
	}
	// A person who may not see the order learns nothing about its past either.
	if body, m := run("anon:EXT", `{"action":"get","id":"`+order+`","as_of":"2026-11-21"}`); m["found"] != false || strings.Contains(body, "2026-0") {
		t.Errorf("LEAK as of a past date: %s", body)
	}
}
