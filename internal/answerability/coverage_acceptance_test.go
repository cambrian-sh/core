package answerability

import (
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-48: the engine shall tell an agent, before it answers, which
// terms of a question the declared ontology does not cover.
//
// Given an ontology without a "warranty return" kind
// When an agent checks data coverage for "warranty returns per supplier"
// Then the answer names "warranty return" as not covered
//
// Real path: the check_data_coverage kernel tool on every agent's menu, called
// with the agent's arguments and read back as the JSON the agent gets.
//
// Scenario: ENGINE-REQ-48 Uncovered term is named
func TestAcceptance_UncoveredTermIsNamed(t *testing.T) {
	decl := &fixedDecl{doc: domain.OntologyDoc{Kinds: []domain.KindSpec{
		{Kind: "supplier", Annotation: approved("a company that sells us parts", "vendor")},
		{Kind: "purchase_order", Annotation: approved("an order placed with a supplier", "PO")},
	}}}
	tl := newTestTool(t, decl)
	m, err := call(t, tl, `{"entities":["warranty return","supplier"]}`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range m["items"].([]any) {
		i := it.(map[string]any)
		got[i["term"].(string)] = i["coverage"].(string)
	}
	if got["warranty return"] != "not_declared" {
		t.Fatalf("warranty return: coverage %q, want not_declared (items %v)", got["warranty return"], got)
	}
	if got["supplier"] != "covered" {
		t.Fatalf("supplier: coverage %q, want covered", got["supplier"])
	}
	if !strings.Contains(m["note"].(string), "say so plainly") {
		t.Fatalf("the answer must tell the agent to say what is not covered: %v", m["note"])
	}
}
