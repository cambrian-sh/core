package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// The coverage-confirmer erase (ENG-2404) without a database: no owners is no
// work, and the clause resolve and erase share names exactly the person's own
// user confirmations.
func TestEraseCoverageConfirmer_Unit(t *testing.T) {
	s := &PgErasureStore{}
	if m, err := s.eraseCoverageConfirmerOf(context.Background(), &erasureRun{}, nil); m || err != nil {
		t.Fatalf("no owners: matched %v, err %v", m, err)
	}
	for _, want := range []string{"confirmed_by = $1", "confirmed_by_kind = 'user'"} {
		if !strings.Contains(coverageConfirmerClause, want) {
			t.Errorf("clause %q lacks %q", coverageConfirmerClause, want)
		}
	}
	// The marker is a non-empty id, so an erased confirmer's rows stay confirmed.
	r := domain.SourceCoverage{ConfirmedBy: domain.PrincipalRef{ID: domain.CoverageConfirmerErased, Kind: domain.PrincipalUser}}
	if !r.Confirmed() || r.ConfirmedBy.String() != "user:[erased]" {
		t.Fatalf("erased confirmer: confirmed %v, rendered %q", r.Confirmed(), r.ConfirmedBy.String())
	}
}
