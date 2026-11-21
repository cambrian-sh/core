package domain

import (
	"errors"
	"fmt"
	"time"
)

// Typed absence (ADR-0161 revision 5, D5/D6; ENG-2424): a value cleared at the
// source — a field emptied in the ERP — is written as an observation of value
// type "cleared" with no value columns, so the source's previous value stops
// being current. Same clocks, identity, evidence, classification and fencing
// as any observation. Observations only: a knowledge item states a value.
//
// It is written only when the same source's current value of the property
// (observed view, at write time) is a value: the store's insert is
// conditional, so an always-empty field leaves no rows and a repeated empty
// delivery creates nothing new. Reads: a source whose latest row of the
// property is a clear has no value for it (objects.Current); another source's
// value is untouched.

// ErrNothingToClear: a cleared row was not written because its source's
// current value of the property is not a value (never had one, or already
// cleared) and no row of its identity is stored. Not a failure: the delivery
// goes on, and the row is no output of it (RecordObservation returns it with
// inserted=false; a chunk merge reports it as ChunkMerge.Skipped).
var ErrNothingToClear = errors.New("nothing to clear: the source has no current value of the property")

// ValueTypeCleared is the statement value type of a typed absence.
const ValueTypeCleared = "cleared"

// ClearedValue is the typed absence of predicate.
func ClearedValue(predicate string) StatementValue {
	return StatementValue{Predicate: predicate, Type: ValueTypeCleared}
}

// CheckClearedObservation refuses a cleared row a property cannot take: an
// undeclared predicate of a strict kind (declared=false, open=false) and a
// series property (an empty reading is no point; series have no single
// current value to clear). ErrKindRefused, like any declaration refusal.
func CheckClearedObservation(kind, predicate string, spec ValueSpec, declared, open bool) error {
	if !declared {
		if open {
			return nil
		}
		return fmt.Errorf("kind %q does not declare predicate %q — a clear of it cannot be expressed: %w", kind, predicate, ErrKindRefused)
	}
	if spec.EffectiveTemporal() == TemporalSeries {
		return fmt.Errorf("kind %q predicate %q is a series: an empty reading is no point and takes no cleared row: %w",
			kind, predicate, ErrKindRefused)
	}
	return nil
}

// ObjectCleared is a property whose value was cleared at the source (ADR-0161
// D6): every source that gave it a value has since cleared it, so it has no
// value. At is the clear's event time, Source the source that cleared it (the
// winner among the clears by the D6 order).
type ObjectCleared struct {
	Property   string
	At         time.Time
	Source     string
	EvidenceID string
}
