package objects_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0185 D1, D2, U1, U3 (ENG-3115) on real Postgres: the study reader
// (WithCandidateLinks) reads confirmed links and never-retracted candidates,
// each with its state and confidence, under the same link fence; a
// candidate a person rejected is never read, and a candidate whose
// supporting evidence the asker may not read is not returned. Every other
// reader reads confirmed links only. The write side is unchanged: a derived
// link written confirmed is refused.
func TestPg_CandidateLinks_StudyReaderOnlyUnderTheFence(t *testing.T) {
	e := newLPEnv(t, "lptest-candidates")
	e.seedEvidence("cl-")
	south := fixtureEvidenceID("cl-south")
	const o1 = "lporder/o1"
	e.mustObserveR(o1, "status", txt("open"), 0, south, "cl:o1")
	for i, c := range []string{"c1", "c2", "c3", "c4"} {
		e.mustObserveR("lpcust/"+c, "segment", txt("seg-"+c), 0, south, fmt.Sprintf("cl:%d", i))
	}
	put := func(to, state string, conf float64, support []domain.EvidenceID, ref string) {
		t.Helper()
		mech := domain.LinkMechanismRecord
		if state == domain.LinkStateCandidate {
			mech = domain.LinkMechanismDerived
		}
		if _, err := e.links.PutLink(e.ctx, domain.Link{NamespaceID: e.ns, FromRef: domain.EntityRef(o1), ToRef: domain.EntityRef("lpcust/" + to),
			Relation: lpVerb, State: state, Mechanism: mech, Producer: "test-near", Confidence: conf, EvidenceID: south,
			AssertedBy: "t", AssertedAt: base, SourceRef: ref, SupportingEvidence: support}); err != nil {
			t.Fatal(err)
		}
	}
	put("c1", domain.LinkStateConfirmed, 1, nil, "cl-l1")
	put("c2", domain.LinkStateCandidate, 0.7, nil, "cl-l2")
	put("c3", domain.LinkStateCandidate, 0.6, []domain.EvidenceID{fixtureEvidenceID("cl-restr")}, "cl-l3")
	put("c4", domain.LinkStateCandidate, 0.8, nil, "cl-l4")
	// c4's candidate is rejected by a person: a rejected candidate is never
	// read, whatever the time.
	if _, err := e.pool.Exec(e.ctx, `UPDATE links SET prior_state = state, state = 'retracted', retracted_at = now()
		WHERE namespace_id = $1 AND source_ref = 'cl-l4'`, e.ns); err != nil {
		t.Fatal(err)
	}
	// U1: the write side's ceiling is unchanged.
	if _, err := e.links.PutLink(e.ctx, domain.Link{NamespaceID: e.ns, FromRef: domain.EntityRef(o1), ToRef: domain.EntityRef("lpcust/c2"),
		Relation: lpVerb, State: domain.LinkStateConfirmed, Mechanism: domain.LinkMechanismDerived, EvidenceID: south,
		AssertedBy: "t", AssertedAt: base, SourceRef: "cl-bad"}); err == nil {
		t.Fatal("a derived link was written confirmed")
	}

	study := objects.NewReader(e.pool, e.onto, e.onto, objects.WithCandidateLinks())
	time.Sleep(20 * time.Millisecond)
	at := time.Now().UTC() // after every link was recorded
	granted := &domain.TagPredicate{AnyOfClauses: [][]string{{"r:south", "r:global"}}}
	links := func(r *objects.Reader, p *domain.TagPredicate) string {
		t.Helper()
		res, err := r.Batch(e.ctx, p, domain.ObjectsBatchRequest{Namespace: e.ns, View: domain.ObjectViewReconstructed,
			Pairs: []domain.ObjectAsOfPair{{EntityID: o1, At: at}}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range res.Items {
			for _, l := range it.Links {
				conf := "-"
				if l.Confidence != nil {
					conf = fmt.Sprint(*l.Confidence)
				}
				if strings.HasSuffix(l.OtherRef, "/c3") && (len(l.SupportingEvidence) != 1 || l.SupportingEvidence[0] != string(fixtureEvidenceID("cl-restr"))) {
					t.Errorf("c3 supporting evidence %v (ENG-3149)", l.SupportingEvidence)
				}
				if l.State == domain.LinkStateCandidate && l.Producer != "test-near" {
					t.Errorf("candidate %s: producer %q, want test-near", l.LinkID, l.Producer)
				}
				out = append(out, strings.TrimPrefix(l.OtherRef, "entity:lpcust/")+":"+l.State+":"+conf)
			}
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	if got := links(e.reader, granted); got != "c1:confirmed:1" {
		t.Fatalf("confirmed reader: %s", got)
	}
	if got := links(study, southOnly); got != "c1:confirmed:1 c2:candidate:0.7" {
		t.Fatalf("study reader, south (no restricted evidence): %s", got)
	}
	if got := links(study, granted); got != "c1:confirmed:1 c2:candidate:0.7 c3:candidate:0.6" {
		t.Fatalf("study reader, granted: %s", got)
	}
	// An as-of list's link filter follows the same rule.
	through := func(r *objects.Reader, segment string) string {
		t.Helper()
		res, err := r.List(e.ctx, granted, domain.ObjectsQuery{Namespace: e.ns, Kind: lpOrder,
			AsOf: &domain.ObjectAsOf{At: at, View: domain.ObjectViewReconstructed, Entities: []string{o1}},
			Links: []domain.ObjectLinkFilter{{Path: []string{lpVerb},
				Where: domain.ObjectCondition{Property: "segment", Op: domain.ObjectOpEq, Values: []domain.StatementValue{txt(segment)}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(ids(res.Rows))
	}
	for _, c := range []struct {
		r       *objects.Reader
		segment string
		want    string
	}{
		{e.reader, "seg-c1", "[lporder/o1]"}, {e.reader, "seg-c2", "[]"},
		{study, "seg-c2", "[lporder/o1]"}, {study, "seg-c4", "[]"},
	} {
		if got := through(c.r, c.segment); got != c.want {
			t.Errorf("%s via %s: %s, want %s", c.segment, c.r.LinkMode(), got, c.want)
		}
	}
}
