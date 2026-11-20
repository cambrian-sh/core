package domain

import (
	"errors"
	"testing"
	"time"
)

// ADR-0161 D7: the coverage vocabulary, row validation and the person-only
// confirmation rule.
func TestHistoryCoverageVocabulary(t *testing.T) {
	d := time.Date(2025, 3, 1, 15, 0, 0, 0, time.FixedZone("x", 3*3600))
	for _, c := range []HistoryCoverage{CoverageKept, CoverageKeptLogged, CoverageOverwritten, CoverageUnknown, CoveragePartialFrom(d)} {
		if !c.Valid() {
			t.Errorf("%q should be valid", c)
		}
	}
	if got := CoveragePartialFrom(d); got != "partial_from 2025-03-01" {
		t.Errorf("partial_from renders %q", got)
	}
	if pf, ok := CoveragePartialFrom(d).PartialFrom(); !ok || !pf.Equal(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("PartialFrom = %v %v", pf, ok)
	}
	for _, c := range []HistoryCoverage{"", "Kept", "partial_from ", "partial_from 2025-13-01", "partial_from yesterday", "kept (log)"} {
		if c.Valid() {
			t.Errorf("%q should be refused", c)
		}
	}
}

func TestSourceCoverageValidate(t *testing.T) {
	ok := SourceCoverage{SourceID: "ingress:a", Kind: "order", Property: "status", Coverage: CoverageOverwritten, ConnectedAt: time.Now()}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if ok.Key() != "order.status" {
		t.Errorf("key %q", ok.Key())
	}
	for name, mut := range map[string]func(*SourceCoverage){
		"no source":    func(c *SourceCoverage) { c.SourceID = " " },
		"no property":  func(c *SourceCoverage) { c.Property = "" },
		"bad coverage": func(c *SourceCoverage) { c.Coverage = "mostly" },
		"no connected": func(c *SourceCoverage) { c.ConnectedAt = time.Time{} },
	} {
		c := ok
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	noKind := ok
	noKind.Kind = ""
	if noKind.Key() != "status" || noKind.Validate() != nil {
		t.Errorf("a row without a kind is valid and keyed by its property")
	}
}

func TestCanConfirmCoverageOnlyAPerson(t *testing.T) {
	if err := CanConfirmCoverage(UserPrincipal("alice")); err != nil {
		t.Fatalf("a person must be able to confirm: %v", err)
	}
	for _, p := range []PrincipalRef{{}, AgentPrincipal("drafter"), SystemPrincipal, MachinePrincipal("m1"), {ID: "d", Kind: PrincipalDaemon}, {ID: "x"}} {
		if err := CanConfirmCoverage(p); !errors.Is(err, ErrCoverageConfirmerNotPerson) {
			t.Errorf("%s confirmed coverage (err %v)", p, err)
		}
	}
}
