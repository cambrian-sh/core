package ontology

import (
	"github.com/google/uuid"

	"github.com/cambrian-sh/core/domain"
)

// fixtureEvidenceID is a test fixture's evidence id in the only stored form,
// "ev_<uuid>" (ADR-0147 D17 step 3): a name maps to a fixed uuid.
func fixtureEvidenceID(name string) domain.EvidenceID {
	return domain.EvidenceID("ev_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
}
