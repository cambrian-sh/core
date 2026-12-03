package domain

import (
	"context"
	"strings"
	"testing"
)

type lineCheck struct{}

func (lineCheck) Name() string { return "lines" }

func (lineCheck) Check(ctx context.Context, ns string, _ OntologyDoc, _ PrincipalRef) []OntologyDraftFinding {
	return []OntologyDraftFinding{{Subject: "relation r", Summary: ns + " as " + PrincipalFromContext(ctx).String()}}
}

func TestRunOntologyDraftChecks_NamesFindingsAndRunsAsTheProposer(t *testing.T) {
	got := RunOntologyDraftChecks(context.Background(), []OntologyDraftCheck{nil, lineCheck{}}, "ns", OntologyDoc{}, AgentPrincipal("a"))
	if len(got) != 1 || got[0].Check != "lines" || got[0].Summary != "ns as agent:a" {
		t.Fatalf("findings: %+v", got)
	}
}

func TestOntologyDraftFinding_LineIsBoundedAndSaysWhenNotChecked(t *testing.T) {
	if l := (OntologyDraftFinding{Subject: "relation r", Summary: "ok", Refusal: "no read port"}).Line(); l != "relation r: not checked: no read port" {
		t.Fatalf("line %q", l)
	}
	long := OntologyDraftFinding{Subject: "s", Summary: strings.Repeat("x", 1000)}.Line()
	if r := []rune(long); len(r) != maxDraftFindingSummary || !strings.HasSuffix(long, "…") {
		t.Fatalf("not bounded: %d", len([]rune(long)))
	}
}
