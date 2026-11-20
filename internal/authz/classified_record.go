package authz

import (
	"context"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/rowfence"
)

// MayReadClassifiedFunc builds the principal-taking row test for records a
// plugin keeps in its OWN tables and classifies with tags — first ADR-0163 D9's
// rule records ("rule records carry classification tags and are read through the
// row fence"; ENG-2350).
//
// A plugin cannot import internal/authz, and AGENTS.md §2.5 forbids it to apply
// a TagPredicate itself; a seam that handed it a predicate would let it choose
// its own scope (the Documents precedent). So the seam takes a PRINCIPAL and the
// record's classification: the predicate is resolved here from the effective
// Authorizer and the transport surface on ctx (readScope, the knowledge-query
// discipline), and the row decision is rowfence.Readable — the same test
// MayReadKnowledgeItem applies to a knowledge item. A principal with no read
// predicate reads nothing (fail closed); ScopeMaintenance reads everything.
//
// The record carries no parties: plugin records are not substrate rows, so a
// party-scoped tag on one denies, as for any row without parties.
func MayReadClassifiedFunc(authorizer domain.Authorizer, log *slog.Logger) func(ctx context.Context, principal domain.PrincipalRef, classification []string) bool {
	if authorizer == nil {
		authorizer = domain.AllowAllAuthorizer{}
	}
	return func(ctx context.Context, principal domain.PrincipalRef, classification []string) bool {
		pred, err := readScope(ctx, authorizer, principal, log, "classified record read")
		if err != nil {
			return false
		}
		if pred.Unfiltered() {
			return true
		}
		return rowfence.Readable(pred, rowfence.Classification{Tags: classification})
	}
}
