package objects_test

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/cambrian-sh/core/domain"
)

// fixtureEvidenceID is a test fixture's evidence id in the only stored form,
// "ev_<uuid>" (ADR-0147 D17 step 3): a name maps to a fixed uuid; an id that
// already has the form is returned unchanged.
func fixtureEvidenceID(name string) domain.EvidenceID {
	if _, err := domain.EvidenceStorageKey(domain.EvidenceID(name)); err == nil {
		return domain.EvidenceID(name)
	}
	return domain.EvidenceID("ev_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
}

// fixtureEvidenceNormaliser rewrites the uuid of each fixture evidence id
// fixtureEvidenceID("<ns>-ev-<i>"), i < n, to "EV<i>". The equality tests
// write the same rows into two namespaces; since D17 step 3 the evidence id
// is a uuid derived from the namespaced name, so it is the one column that
// differs between the arms by construction. Replacing the bare uuid covers
// both stored forms (the uuid column and "ev_<uuid>" in an object's prov).
func fixtureEvidenceNormaliser(ns string, n int) *strings.Replacer {
	pairs := make([]string, 0, 2*n)
	for i := 0; i < n; i++ {
		key, err := domain.EvidenceStorageKey(fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)))
		if err != nil {
			panic(err)
		}
		pairs = append(pairs, key, fmt.Sprintf("EV%d", i))
	}
	return strings.NewReplacer(pairs...)
}
