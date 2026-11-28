package ontology

import (
	"encoding/json"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3127 end to end: an agent drafts a relation's meaning, a person
// approves it, it applies live (additive), survives a reload, and an agent
// reads it through ForAgents with its provenance. Stored rows carrying it
// load leniently on a binary that does not know the field (U5).
func TestPg_RelationAnnotation_DraftApproveReadBack(t *testing.T) {
	r, ctx := newPgDraftRig(t)
	const ns = "rel-ann"
	cleanNamespace(t, r.pool, ns)
	change := domain.OntologyDoc{Relations: []domain.RelationSpec{{Name: "placed_by", Family: domain.LinkFamilyRelation,
		Annotation: &domain.Annotation{Description: "the customer who placed an order", Synonyms: []string{"ordered by"}}}}}
	res, err := r.d.Propose(ctx, agentP, aliceP, DraftProposal{Namespace: ns, Change: change, Reason: "describe the join"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Draft.Class != domain.ChangeAdditive {
		t.Fatalf("class %s: %+v", res.Draft.Class, res.Draft.Changes)
	}
	if rs, _ := r.o.Current(ns).Relations.Spec("placed_by"); rs.Annotation != nil {
		t.Fatal("live before approval")
	}
	if it := r.answer(t, ctx, res.Draft.ApprovalID, true, "bob"); it.State != domain.ApprovalApproved {
		t.Fatalf("approval %+v", it)
	}
	rs, _ := r.o.Current(ns).Relations.Spec("placed_by")
	a := rs.ForAgents().Annotation
	if a == nil || a.Source != agentP.String() || a.ApprovedBy != "user:bob" || a.Description != "the customer who placed an order" {
		t.Fatalf("agent view %+v (stored %+v)", a, rs.Annotation)
	}
	o2, err := Load(ctx, r.pool, seedDoc(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	if rs2, _ := o2.Current(ns).Relations.Spec("placed_by"); rs2.ForAgents().Annotation == nil {
		t.Fatal("the relation's meaning did not survive a reload")
	}
	// U5: the stored row decodes leniently into a shape without the field.
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT declarations::text FROM ontology_declarations WHERE namespace = $1 ORDER BY version DESC LIMIT 1`, ns).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var old struct {
		Relations []struct {
			Name   string `json:"name"`
			Family string `json:"family"`
		} `json:"relations"`
	}
	if err := json.Unmarshal(raw, &old); err != nil || len(old.Relations) != 1 || old.Relations[0].Name != "placed_by" {
		t.Fatalf("lenient read: %+v %v", old, err)
	}
}
