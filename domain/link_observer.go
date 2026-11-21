package domain

import "context"

// LinkObserver receives the links a person confirmed in the operator review
// lane (contracts 0098/0109), after the confirmation is durable.
//
// It exists so work that depends on confirmed links can follow a confirmation
// made outside ingress: the premium characteristic evaluator re-judges the
// linked objects, because a confirmed link is an applicability input and
// ADR-0161 D3 records a new evaluation when one arrives later (ENG-2419).
// Declared in domain so a plugin in another module can implement it (core's
// internal packages are not importable from premium); contributed through
// app.Registry.AddLinkObserver.
//
// Observation, never enforcement: the confirmation has already happened and
// cannot be refused or undone from here. Add-many. Called synchronously after
// the write, with the request's ctx; the implementation MUST NOT panic, MUST
// handle its own errors (log them) and should return promptly.
type LinkObserver interface {
	LinksConfirmed(ctx context.Context, namespace string, links []Link)
}

// MultiLinkObserver fans one confirmation out to several observers, so the call
// site stays a single nil check.
type MultiLinkObserver []LinkObserver

func (m MultiLinkObserver) LinksConfirmed(ctx context.Context, namespace string, links []Link) {
	for _, o := range m {
		if o != nil {
			o.LinksConfirmed(ctx, namespace, links)
		}
	}
}
