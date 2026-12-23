package authz

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// RequireTags narrows a resolved read predicate to the rows that carry every
// tag in tags (ADR-2110, CAMBR-TK327): a study about people reads only the
// rows of the one area its data owner approved, and rows of other areas never
// leave the store. AGENTS.md §2.5: the limit is a predicate term the store
// pushes into SQL, never a loop over rows.
//
// It only ever narrows (INV-1):
//   - the tags are added to RequiredTags, which every enforcement point
//     already applies;
//   - a bypass predicate loses its bypass, so the system scope is limited
//     too; its owner fence (Owners) is kept, and AllOwners, honoured only with
//     Bypass, is dropped;
//   - the own-rows exemption is limited by the same tags, so an own row
//     outside the area is not admitted through it;
//   - a ledger grant is dropped: it can only add ledger rows.
//
// No tags returns pred unchanged. A nil pred stays nil (the caller already
// refused it). An empty tag is refused rather than ignored.
func RequireTags(pred *domain.TagPredicate, tags []string) (*domain.TagPredicate, error) {
	if len(tags) == 0 || pred == nil {
		return pred, nil
	}
	for i, t := range tags {
		if strings.TrimSpace(t) == "" {
			return nil, fmt.Errorf("%w: require_tags[%d] is empty", domain.ErrObjectsInvalid, i)
		}
	}
	n := narrowed(*pred, tags)
	if pred.OwnRows != nil {
		own := narrowed(*pred.OwnRows, tags)
		n.OwnRows = &own
	}
	return &n, nil
}

func narrowed(p domain.TagPredicate, tags []string) domain.TagPredicate {
	req := slices.Clone(p.RequiredTags)
	for _, t := range tags {
		if !slices.Contains(req, t) {
			req = append(req, t)
		}
	}
	p.RequiredTags = req
	p.AnyOfClauses = slices.Clone(p.AnyOfClauses)
	p.ForbiddenTags = slices.Clone(p.ForbiddenTags)
	p.PartyScopedTags = slices.Clone(p.PartyScopedTags)
	p.PartyIdentities = slices.Clone(p.PartyIdentities)
	p.Owners = slices.Clone(p.Owners)
	p.Bypass = false
	p.AllOwners = false
	p.LedgerRuns = nil
	return p
}
