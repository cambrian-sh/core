package app

import (
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// ENG-3254: an unset organisation.timezone gives the calendar no location
// (dated in UTC, but not declared); a set one is declared.
func TestOrganisationLocation_DeclaredOnlyWhenSet(t *testing.T) {
	cfg := &config.Config{}
	if loc := organisationLocation(cfg); loc != nil {
		t.Fatalf("unset: %v; want nil", loc)
	}
	cfg.Organisation.Timezone = "Europe/Istanbul"
	loc := organisationLocation(cfg)
	if loc == nil || loc.String() != "Europe/Istanbul" {
		t.Fatalf("set: %v", loc)
	}
}
