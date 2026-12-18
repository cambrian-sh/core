package domain

import "context"

// DocumentIngestFunc hands one admitted document to memory ingestion. It answers
// false when the document was not accepted (the ingestion queue is full).
type DocumentIngestFunc func(ctx context.Context, doc ExternalDocument) bool

// DocumentRouter is a document pipeline head: where an admitted document from a
// data entry point (the /v1/ingest webhook) enters its pipeline. ADR-0380:
// every arrival, data or chat, is the head of a pipeline, and an entry point
// writes nothing to memory past its pipeline (ENGINE-REQ-4, CAMBR-DF79).
//
// It is reached only after admission (the webhook's token or operator bearer,
// the writer principal, the owner-tag filter); a head cannot see or skip any of
// it. `handled=false` means "not mine": the caller enters the document through
// the kernel's built-in head, FixedDocumentHead. A plugin's graph head answers
// false for an entry point with no armed document pipeline.
type DocumentRouter interface {
	RouteDocument(ctx context.Context, doc ExternalDocument, ingest DocumentIngestFunc) (handled, accepted bool)
}

// FixedDocumentHead is the OSS kernel's built-in document pipeline head, beside
// the chat head FixedTurnHead (ADR-0380): the one fixed pipeline `ingress →
// ingest`, with no graph authoring. It always handles the document, and
// handling it is exactly one call: ingest(ctx, doc). Changing what it does is a
// contract change for any graph head that replaces it.
type FixedDocumentHead struct{}

// RouteDocument satisfies DocumentRouter: always handled, one ingest call.
func (FixedDocumentHead) RouteDocument(ctx context.Context, doc ExternalDocument, ingest DocumentIngestFunc) (bool, bool) {
	if ingest == nil {
		return true, false
	}
	return true, ingest(ctx, doc)
}

// RouteDocumentThroughHead runs one admitted document through exactly one
// pipeline head: the plugin's graph head when it handles the document, else
// FixedDocumentHead. It is the only path from a data entry point to ingest.
func RouteDocumentThroughHead(ctx context.Context, router DocumentRouter, doc ExternalDocument, ingest DocumentIngestFunc) bool {
	if router != nil {
		if handled, accepted := router.RouteDocument(ctx, doc, ingest); handled {
			return accepted
		}
	}
	_, accepted := FixedDocumentHead{}.RouteDocument(ctx, doc, ingest)
	return accepted
}
