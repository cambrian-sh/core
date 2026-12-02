package domain

import (
	"context"
	"time"
)

// History-load facts of a kind's sources (ENG-3359; ADR-0192 D2, D4). A
// study's dataset admits a value from a declared history load whatever its
// source's recorded coverage (D4: covered from its first event time), so what
// an agent reads about a source's coverage must say whether, and how much of,
// that source's data arrived that way. Without it the catalogue could only
// say "excluded unless it came in a declared history load", and an agent
// whose history had all come in one asked a person for a waiver it did not
// need (live run R-20261202T004427Z-e1-rerun21).
//
// The read is a fenced aggregate, like every other object read: a row the
// reader may not see adds nothing to a count or to a date.

// ObjectHistoryLoadQuery asks for the history-load facts of one kind's
// values from the given sources.
type ObjectHistoryLoadQuery struct {
	// Namespace "" = the default namespace.
	Namespace string
	// Kind is a declared kind; its values are the observations of its
	// objects (entity ids under its id prefix).
	Kind string
	// Sources are the logical sources to read (an ingress's source id); at
	// most ObjectHistoryLoadMaxSources. Empty = every source that holds
	// values of the kind (ENG-3367).
	Sources []string
}

// ObjectHistoryLoadMaxSources bounds one history-load read.
const ObjectHistoryLoadMaxSources = 50

// ObjectHistoryLoad is what one source holds of one property of a kind: the
// observations still in force, how many of them came in a declared history
// load, and those history-load values' event-time span.
type ObjectHistoryLoad struct {
	Source   string
	Property string
	// Total is how many observations from the source the reader may see.
	Total int
	// Values is how many of them came in a declared history load.
	Values int
	// First and Last are the history-load values' earliest and latest event
	// times; zero when Values is 0.
	First time.Time
	Last  time.Time
}

// ObjectHistoryLoads reads history-load facts as a principal
// (KernelServices.HistoryLoads).
type ObjectHistoryLoads interface {
	HistoryLoads(ctx context.Context, principal PrincipalRef, q ObjectHistoryLoadQuery) ([]ObjectHistoryLoad, error)
}
