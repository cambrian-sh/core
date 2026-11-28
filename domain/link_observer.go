package domain

import "context"

// LinkObserver receives the links a person confirmed — or the confirmed links a
// person retracted — in the operator review lane (contracts 0098/0109), after
// the write is durable.
//
// It exists so work that depends on confirmed links can follow a change made
// outside ingress: the premium characteristic evaluator re-judges the linked
// objects, because a confirmed link is an applicability input and ADR-0161 D3
// records a new evaluation when one arrives later (ENG-2419) or goes away
// (ENG-2433). Declared in domain so a plugin in another module can implement it
// (core's internal packages are not importable from premium); contributed
// through app.Registry.AddLinkObserver.
//
// Observation, never enforcement: the write has already happened and cannot be
// refused or undone from here. Add-many. Called synchronously after the write,
// with the request's ctx; the implementation MUST NOT panic, MUST handle its own
// errors (log them) and should return promptly.
type LinkObserver interface {
	// LinksConfirmed hears the confirmations a person made.
	LinksConfirmed(ctx context.Context, namespace string, links []Link)
	// LinksRetracted hears the retracted rows that were CONFIRMED before the
	// retraction, each as it now stands (state retracted, retracted_at set).
	LinksRetracted(ctx context.Context, namespace string, links []Link)
	// CandidatesRetracted hears the CANDIDATE rows a person retracted or
	// rejected (row-level, by producer, or the claim-level rejection). A
	// study may have read them (ADR-0185 D2), so the results that used one
	// are flagged for review (D4 safeguard 5). Work that reads confirmed
	// links only ignores it.
	CandidatesRetracted(ctx context.Context, namespace string, links []Link)
}

// MultiLinkObserver fans one confirmation or retraction out to several
// observers, so the call site stays a single nil check.
type MultiLinkObserver []LinkObserver

func (m MultiLinkObserver) LinksConfirmed(ctx context.Context, namespace string, links []Link) {
	for _, o := range m {
		if o != nil {
			o.LinksConfirmed(ctx, namespace, links)
		}
	}
}

func (m MultiLinkObserver) LinksRetracted(ctx context.Context, namespace string, links []Link) {
	for _, o := range m {
		if o != nil {
			o.LinksRetracted(ctx, namespace, links)
		}
	}
}

func (m MultiLinkObserver) CandidatesRetracted(ctx context.Context, namespace string, links []Link) {
	for _, o := range m {
		if o != nil {
			o.CandidatesRetracted(ctx, namespace, links)
		}
	}
}
