package asofpg_test

import (
	"sync"

	"github.com/google/uuid"

	"github.com/cambrian-sh/core/domain"
)

// fixtureEvidenceNames maps a fixture evidence id back to the name it was
// made from, so a rendering that strips a namespace prefix off names still
// compares two namespaces' views.
var fixtureEvidenceNames sync.Map

// fixtureEvidenceID is a test fixture's evidence id in the only stored form,
// "ev_<uuid>" (ADR-0147 D17 step 3): a name maps to a fixed uuid.
func fixtureEvidenceID(name string) domain.EvidenceID {
	id := domain.EvidenceID("ev_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
	fixtureEvidenceNames.Store(string(id), name)
	return id
}

// fixtureEvidenceName is the name behind a fixture id; any other string is
// returned unchanged.
func fixtureEvidenceName(id string) string {
	if n, ok := fixtureEvidenceNames.Load(id); ok {
		return n.(string)
	}
	return id
}
