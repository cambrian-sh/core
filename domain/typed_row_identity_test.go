package domain

import "testing"

// QualifySourceRef is the inverse of ParseRevisionQualifiedRef (ADR-0147 D17):
// every qualified identity splits and renders back to itself, and a ref that
// is not revision-qualified renders as its base.
func TestQualifySourceRefRoundTrips(t *testing.T) {
	for _, ref := range []string{
		"ingress:erp:SO-1@r3#" + "ab01cd",
		"ingress:erp:SO-1:order/SO-1:qty@r12",
		"a@rb:e:p@r1#chg-42",
		"x@r999999999#rev",
	} {
		base, rev, srev, ok := ParseRevisionQualifiedRef(ref)
		if !ok {
			t.Fatalf("%q does not parse", ref)
		}
		if got := QualifySourceRef(base, rev, srev); got != ref {
			t.Errorf("QualifySourceRef(Parse(%q)) = %q", ref, got)
		}
	}
	for _, c := range []struct {
		base string
		rev  int
		srev string
		want string
	}{
		{"direct-ref", 0, "", "direct-ref"},
		{"direct-ref", 0, "ignored", "direct-ref"},
		{"b", 2, "", "b@r2"},
		{"b", 2, "s", "b@r2#s"},
	} {
		if got := QualifySourceRef(c.base, c.rev, c.srev); got != c.want {
			t.Errorf("QualifySourceRef(%q, %d, %q) = %q, want %q", c.base, c.rev, c.srev, got, c.want)
		}
	}
}
