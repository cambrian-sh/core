package postgres

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// as_of's value filter and keyset page (ENG-2613, ADR-0166 S1) against a real,
// migrated Postgres (PG_TEST_DSN): the filter keeps only rows whose item
// carries the entity value, the page continues strictly after its cursor, the
// pages together are the unpaged answer, and the fence still applies before the
// limit.

const vfKind = "casetest_vfilter"

func TestPg_AsOf_ValueFilterAndKeysetPages(t *testing.T) {
	ks, _, plane, pool, ctx := newCaseStores(t, domain.KindSpec{Kind: vfKind, Predicates: map[string]domain.ValueSpec{
		"set": {Type: "entity"}, "status": {Type: "text"}}})
	for i := 0; i < 7; i++ {
		set := "set/a"
		if i%3 == 0 {
			set = "set/b"
		}
		for _, by := range []string{"erp", "crm"} {
			classes := []string{}
			if by == "crm" {
				classes = []string{"finance"}
			}
			if _, _, err := ks.PutItem(ctx, domain.KnowledgeItem{Kind: vfKind, EntityID: fmt.Sprintf("o%d", i), AssertedBy: by,
				SourceRef: fmt.Sprintf("%s-%d", by, i), AssertedAt: caseT0.Add(time.Duration(i) * time.Minute), Classification: classes,
				Values: []domain.StatementValue{{Predicate: "set", Type: "entity", EntityRef: set}, ctext("status", "open")}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	ask := func(scope *domain.TagPredicate, q domain.KnowledgeQuery) []string {
		t.Helper()
		q.Kind, q.ItemKind, q.AsOf = domain.QueryAsOf, vfKind, at
		res, err := plane.Query(ctx, q, scope)
		if err != nil {
			t.Fatalf("%+v: %v", q, err)
		}
		var out []string
		for _, r := range res.Rows {
			out = append(out, fmt.Sprintf("%v/%v", r["entity_id"], r["actor"]))
		}
		return out
	}
	all := &domain.TagPredicate{Bypass: true}
	onlyA := &domain.ValueEntityFilter{Predicate: "set", Refs: []string{"set/a"}}
	got := ask(all, domain.KnowledgeQuery{ValueEntity: onlyA, Limit: 100})
	if strings.Join(got, ",") != "o1/crm,o1/erp,o2/crm,o2/erp,o4/crm,o4/erp,o5/crm,o5/erp" {
		t.Fatalf("filtered as_of = %v", got)
	}
	// Pages of 3 rows, each after the last row of the one before, add up to
	// the unpaged answer.
	var paged []string
	q := domain.KnowledgeQuery{ValueEntity: onlyA, Limit: 3}
	for i := 0; i < 10; i++ {
		page := ask(all, q)
		paged = append(paged, page...)
		if len(page) < 3 {
			break
		}
		last := strings.SplitN(page[len(page)-1], "/", 2)
		q.AfterEntity, q.AfterActor = last[0], last[1]
	}
	if strings.Join(paged, ",") != strings.Join(got, ",") {
		t.Fatalf("pages %v differ from the answer %v", paged, got)
	}
	// The fence applies before the limit: a reader without finance gets full
	// pages of what it may read.
	noFin := &domain.TagPredicate{ForbiddenTags: []string{"finance"}}
	if page := ask(noFin, domain.KnowledgeQuery{ValueEntity: onlyA, Limit: 3}); strings.Join(page, ",") != "o1/erp,o2/erp,o4/erp" {
		t.Fatalf("narrow page = %v", page)
	}
	// A filter naming another predicate, or no matching ref, finds nothing.
	if got := ask(all, domain.KnowledgeQuery{ValueEntity: &domain.ValueEntityFilter{Predicate: "status", Refs: []string{"set/a"}}, Limit: 100}); len(got) != 0 {
		t.Fatalf("a filter on another predicate matched %v", got)
	}
}
