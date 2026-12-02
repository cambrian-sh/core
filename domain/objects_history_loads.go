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
	// most ObjectHistoryLoadMaxSources. Empty = none: the answer is empty.
	Sources []string
}

// ObjectHistoryLoadMaxSources bounds one history-load read.
const ObjectHistoryLoadMaxSources = 50

// ObjectHistoryLoad is what one source's declared history loads hold of one
// property of a kind: the observations still in force whose evidence came in
// a declared history load, and their event-time span.
type ObjectHistoryLoad struct {
	Source   string
	Property string
	// Values is how many such observations the reader may see.
	Values int
	// First and Last are their earliest and latest event times.
	First time.Time
	Last  time.Time
}

// ObjectHistoryLoads reads history-load facts as a principal
// (KernelServices.HistoryLoads).
type ObjectHistoryLoads interface {
	HistoryLoads(ctx context.Context, principal PrincipalRef, q ObjectHistoryLoadQuery) ([]ObjectHistoryLoad, error)
}
