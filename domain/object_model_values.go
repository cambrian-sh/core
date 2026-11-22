package domain

import (
	"context"
	"time"
)

// Model values on object reads (ADR-0165 D13, revision 3; ENG-2637, owner
// decision 2026-11-22 option A).
//
// A model use (ADR-0165 D9) answers questions about objects — "churn risk of
// this customer" — and its live scoring records every answer (D7). These types
// carry those recorded answers onto the object reads, so people, agents, rules
// and monitors see them where they look at the object.
//
// Core owns the seam, not the answers: one plugin installs an
// ObjectModelValueSource (app.Registry.SetObjectModelValueSource), and the
// kernel calls it inside every object read AFTER the access fence, with only
// the objects the reader may see. The request carries a Readable test the
// kernel built from the reader's resolved predicate through the one row fence
// (internal/authz/rowfence), so the source never sees or chooses a predicate
// (AGENTS.md §2.5). The source reads recorded answers only; a read never
// scores (ADR-0165 D13 "one pathway").
//
// Rejected (owner, 2026-11-22): a premium-only tool and service (object reads
// and the console would not show the value) and writing predictions as
// observations through ingest (a derived value would enter the evidence store
// as a fact and follow the property's access instead of the model's).

// Modes of an ObjectModelValue: what answered.
const (
	// ObjectModelModeModel: the live model version's score.
	ObjectModelModeModel = "model"
	// ObjectModelModeFallback: the version's pinned fallback rule answered
	// (degraded model, stale or missing inputs); its answer is true or false,
	// never a score.
	ObjectModelModeFallback = "fallback"
	// ObjectModelModeCannotCheck: nothing could answer — the fallback rule
	// answered unknown, or no answer was recorded. Never a number.
	ObjectModelModeCannotCheck = "cannot_check"
)

// ObjectModelValue is one model use's recorded answer about an object, as the
// reader may see it.
type ObjectModelValue struct {
	// Use is the serving use's name; Model the model it is served by; Ref the
	// answering version as model@number ("" when nothing was recorded).
	Use   string
	Model string
	Ref   string
	// Mode is ObjectModelMode*.
	Mode string
	// Score is set in model mode only.
	Score *float64
	// FallbackRule is the pinned fallback rule@version (fallback and cannot
	// check when the rule was asked); FallbackAnswer its answer in fallback
	// mode.
	FallbackRule   string
	FallbackAnswer *bool
	// Reasons say why the fallback answered, why nothing could be checked,
	// or why the answer is stale.
	Reasons []string
	// ScoredAt is the time T the answer is for; RecordedAt when it was
	// recorded. Both zero when nothing was recorded.
	ScoredAt   time.Time
	RecordedAt time.Time
	// Age is the evaluation time (now, or the as-of time) minus ScoredAt;
	// Stale marks an answer older than the use's declared maximum age, or —
	// on a current read — made by a version that no longer serves.
	Age   time.Duration
	Stale bool
	// PredictionID is the recorded answer's id (ADR-0165 D10), "" when none.
	PredictionID string
}

// ObjectModelSubject is one object a read returns, with the time its answer is
// evaluated at: now on a current read, T on an as-of read (each batch pair its
// own T).
type ObjectModelSubject struct {
	EntityID string
	Kind     string
	At       time.Time
}

// ObjectModelValuesRequest asks for the model values of objects the reader
// already may see.
type ObjectModelValuesRequest struct {
	Namespace string
	Subjects  []ObjectModelSubject
	// AsOf is true on an as-of read: only answers scored and recorded by each
	// subject's At count, and the version serving today is not consulted.
	AsOf bool
	// Readable is the reader's row fence over a classification (tags), built
	// by the kernel from the reader's resolved predicate. Never nil from the
	// kernel; a source receiving nil must answer nothing.
	Readable func(classification []string) bool
}

// ObjectModelValueSource answers model values for object reads: one slice per
// request subject, in subject order (a batch may hold one entity at several
// times); a subject with no readable value gets an empty slice. A shorter
// answer leaves the remaining subjects without values.
type ObjectModelValueSource interface {
	ObjectModelValues(ctx context.Context, req ObjectModelValuesRequest) ([][]ObjectModelValue, error)
}

// NoObjectModelValues is the OSS default: no plugin serves models, so no read
// carries a model value.
type NoObjectModelValues struct{}

// ObjectModelValues implements ObjectModelValueSource.
func (NoObjectModelValues) ObjectModelValues(context.Context, ObjectModelValuesRequest) ([][]ObjectModelValue, error) {
	return nil, nil
}
