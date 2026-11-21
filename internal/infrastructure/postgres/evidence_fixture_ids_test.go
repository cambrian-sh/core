package postgres

import (
	"github.com/google/uuid"

	"github.com/cambrian-sh/core/domain"
)

// fixtureEvidenceID is a deterministic "ev_<uuid>" evidence id for a test
// name: evidence ids are stored as uuid (ADR-0147 D17 step 3, migration 0082),
// so a fixture id must have that form; the name keeps fixtures readable.
func fixtureEvidenceID(name string) domain.EvidenceID {
	return domain.EvidenceID("ev_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
}

// fixtureEvidenceKey is fixtureEvidenceID's stored form (the bare uuid), for a
// literal in raw SQL.
func fixtureEvidenceKey(name string) string {
	return string(fixtureEvidenceID(name))[len(domain.EvidenceIDPrefix):]
}
