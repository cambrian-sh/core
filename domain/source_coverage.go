package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Source history coverage (ADR-0161 D7): for every (source, kind, property) a
// mapping writes, how much of the property's PAST the source keeps — whether
// an earlier value can still be observed after it changed. Cambrian claims only
// observed history; the coverage says how far that claim reaches.
//
// Core owns the vocabulary and the store; premium drafts coverage from the
// connector (or from the mapping where the connector says nothing) and a
// PERSON confirms it before the mapping activates (Arm). The store holds the
// draft and the confirmation side by side, so an unconfirmed draft is visible
// as such and never mistaken for a confirmed one.

// HistoryCoverage is one value of the ADR-0161 D7 vocabulary.
type HistoryCoverage string

const (
	// CoverageKept: the source keeps every earlier value.
	CoverageKept HistoryCoverage = "kept"
	// CoverageKeptLogged: earlier values survive only as the source's change
	// log recorded them (ADR-0162 D6); writes the log misses are known gaps.
	CoverageKeptLogged HistoryCoverage = "kept (log-recorded changes)"
	// CoverageOverwritten: the source keeps only the current value; history
	// is what Cambrian itself observed from the connection date on.
	CoverageOverwritten HistoryCoverage = "overwritten"
	// CoverageUnknown: nobody has said. The honest default of a draft whose
	// connector cannot tell.
	CoverageUnknown HistoryCoverage = "unknown"

	coveragePartialPrefix = "partial_from "
	coverageDateLayout    = "2006-01-02"
)

// CoveragePartialFrom is "partial_from <date>": the source keeps earlier
// values from that date on and nothing before it.
func CoveragePartialFrom(d time.Time) HistoryCoverage {
	return HistoryCoverage(coveragePartialPrefix + d.UTC().Format(coverageDateLayout))
}

// PartialFrom returns the date of a "partial_from <date>" value.
func (c HistoryCoverage) PartialFrom() (time.Time, bool) {
	s := string(c)
	if !strings.HasPrefix(s, coveragePartialPrefix) {
		return time.Time{}, false
	}
	d, err := time.Parse(coverageDateLayout, s[len(coveragePartialPrefix):])
	if err != nil {
		return time.Time{}, false
	}
	return d, true
}

// Valid reports whether c is in the ADR-0161 D7 vocabulary.
func (c HistoryCoverage) Valid() bool {
	switch c {
	case CoverageKept, CoverageKeptLogged, CoverageOverwritten, CoverageUnknown:
		return true
	}
	_, ok := c.PartialFrom()
	return ok
}

// SourceCoverage is the coverage of one (source, kind, property).
type SourceCoverage struct {
	// SourceID is the logical source (an ingress's source id, "ingress:<id>").
	SourceID string
	// Kind is the object kind the property belongs to; "" when the mapping
	// does not say (entity ids taken verbatim from the payload).
	Kind     string
	Property string
	Coverage HistoryCoverage
	// ConnectedAt is the connection date: observed history starts here.
	ConnectedAt time.Time
	// KnownGaps names what the coverage does not see (for a change log: writes
	// made with tracking disabled, imports, direct database writes). Free text
	// for the person confirming; "" = none known.
	KnownGaps string
	// DraftedBy names who drafted the value (a connector or the studio's
	// mapping drafter); DraftedAt when.
	DraftedBy string
	DraftedAt time.Time
	// ConfirmedBy is the person who confirmed this exact value; zero while the
	// value is only drafted. A re-draft that changes the value or the
	// connection date clears it.
	ConfirmedBy PrincipalRef
	ConfirmedAt time.Time
}

// Confirmed reports whether a person confirmed this value.
func (c SourceCoverage) Confirmed() bool { return !c.ConfirmedBy.IsZero() }

// CoverageConfirmerErased replaces the id of a confirming person who was erased
// (ADR-0137 subject-wide erase, ADR-0161 D12): the row stays confirmed, by a
// user principal whose identity is gone (rendered "user:[erased]").
const CoverageConfirmerErased = "[erased]"

// Key renders "<kind>.<property>" (or the property alone when the kind is
// unknown) — how a refusal names the row to a person.
func (c SourceCoverage) Key() string {
	if c.Kind == "" {
		return c.Property
	}
	return c.Kind + "." + c.Property
}

// Validate refuses a row the store must not hold.
func (c SourceCoverage) Validate() error {
	switch {
	case strings.TrimSpace(c.SourceID) == "":
		return fmt.Errorf("source coverage: source id is required")
	case strings.TrimSpace(c.Property) == "":
		return fmt.Errorf("source coverage %s: property is required", c.SourceID)
	case !c.Coverage.Valid():
		return fmt.Errorf("source coverage %s %s: %q is not in the ADR-0161 D7 vocabulary (kept | kept (log-recorded changes) | overwritten | partial_from <YYYY-MM-DD> | unknown)",
			c.SourceID, c.Key(), c.Coverage)
	case c.ConnectedAt.IsZero():
		return fmt.Errorf("source coverage %s %s: connection date is required", c.SourceID, c.Key())
	}
	return nil
}

// ErrCoverageConfirmerNotPerson refuses a confirmation by anything but a
// person (ADR-0161 D7: drafted from the connector, confirmed by a person).
var ErrCoverageConfirmerNotPerson = errors.New("source coverage: only a person may confirm history coverage")

// CanConfirmCoverage reports whether p may confirm coverage: a person, i.e. a
// user principal established by the operator plane. Agents, daemons, machines
// and the kernel itself draft; they never confirm. (A person arriving as
// `agent:<id>` during the ADR-0142 stage-1 kind migration is refused too —
// confirmation is a console act.)
func CanConfirmCoverage(p PrincipalRef) error {
	if p.IsZero() || p.Kind != PrincipalUser {
		return fmt.Errorf("%w (caller %s)", ErrCoverageConfirmerNotPerson, p)
	}
	return nil
}

// CoverageConfirmation is one person's confirmation of a source's drafted
// coverage. Corrections replace drafted values (matched by kind and property)
// before the confirmation applies: a person who disagrees with the draft says
// so in the same act, and the corrected value is what is confirmed.
type CoverageConfirmation struct {
	SourceID    string
	By          PrincipalRef
	At          time.Time
	Corrections []SourceCoverage
}

// SourceCoverageStore is the core coverage store (ADR-0161 D7, D13: core
// store, premium producer).
type SourceCoverageStore interface {
	// DraftCoverage upserts drafted rows. A row whose coverage, connection
	// date and known gaps are unchanged keeps its confirmation; any change
	// clears it, so a new draft is never active on an old confirmation.
	DraftCoverage(ctx context.Context, rows []SourceCoverage) error
	// ConfirmCoverage applies the corrections and confirms every row of the
	// source as c.By (CanConfirmCoverage first). It returns the confirmed rows.
	ConfirmCoverage(ctx context.Context, c CoverageConfirmation) ([]SourceCoverage, error)
	// ListCoverage returns the source's rows ordered by kind, property.
	ListCoverage(ctx context.Context, sourceID string) ([]SourceCoverage, error)
}
