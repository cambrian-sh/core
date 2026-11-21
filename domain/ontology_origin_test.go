package domain

import (
	"context"
	"testing"
)

// The writer's origin travels with the context to the store writes that emit
// on their own (ADR-0168 D1); an invalid origin is ignored, an absent one
// falls back to the emitter's default.
func TestOntologyOriginFromContext(t *testing.T) {
	ctx := context.Background()
	if got := OntologyOriginFrom(ctx, OntologyOriginLive); got != OntologyOriginLive {
		t.Fatalf("no origin set: %q, want the default", got)
	}
	if got := OntologyOriginFrom(WithOntologyOrigin(ctx, OntologyOriginFill), OntologyOriginLive); got != OntologyOriginFill {
		t.Fatalf("fill set: %q", got)
	}
	if got := OntologyOriginFrom(WithOntologyOrigin(ctx, "backfill"), OntologyOriginRepair); got != OntologyOriginRepair {
		t.Fatalf("an invalid origin must be ignored: %q", got)
	}
}
