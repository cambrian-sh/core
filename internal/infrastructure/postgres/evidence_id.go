package postgres

import "github.com/cambrian-sh/core/domain"

// optionalEvidenceKey is the storage key of an optional evidence id for a
// nullable uuid column (ADR-0147 D17 step 3): nil for "", the uuid text bound
// as $n::text::uuid otherwise, ErrEvidenceIDForm for an id without that form.
func optionalEvidenceKey(id domain.EvidenceID) (*string, error) {
	if id == "" {
		return nil, nil
	}
	k, err := domain.EvidenceStorageKey(id)
	if err != nil {
		return nil, err
	}
	return &k, nil
}
