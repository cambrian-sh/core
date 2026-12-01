// Package objects holds the operational object model's current state (ADR-0149
// D3, D4, D8): one generated objects_<kind> table per kind declared with
// Table, one row per object, one typed column per declared property.
//
// History (observations, knowledge items and their resolutions) stays the only
// truth. The tables are a derived, rebuildable view, and this package is their
// only writer:
//
//   - Current (this file) is the ONE current-value function: pure, it picks
//     each property's value from an object's candidates;
//   - PlanTables / Generate (tables.go) are the ONE generator: DDL from the
//     live ontology, run by internal/ontology at boot and on every applied
//     change;
//   - ApplyStateTx (state.go) is the ONE maintainer, called inside the
//     transaction of every write that changes "current"; Rebuild recomputes a
//     whole table through the same function, so rebuild equals incremental.
//
// Reading the tables is ADR-0149 P4: Reader.List (the objects query, D6) and
// Reader.Get (GetObject, D7) — validate.go, plan.go, token.go (pure), exec.go
// and get.go (I/O).
package objects

import (
	"sort"
	"strings"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Candidate is one value history offers for one property of one object: a
// non-retired observation, or a value of a knowledge item that is a current
// resolution winner.
type Candidate struct {
	Predicate string
	Value     domain.StatementValue
	// At is the event time: an observation's occurred_at, an item's asserted_at.
	At time.Time
	// Source is who said it: an observation's evidence source_id ("" without
	// evidence), an item's asserted_by. Per-property Authority ranks it.
	Source string
	// ID breaks a tie at equal rank and time (the larger wins); unique per row:
	// "o" + the zero-padded observation id, "i" + the item id.
	ID string
	// SourceOrder is the source's own order of an observation: its source
	// revision when that is a decimal number (a change-log row's change id),
	// canonical (no leading zeros), else "". Between rows of one source at
	// equal event time it decides before ID (sourceOrderLess, LatestRowOrder).
	SourceOrder string
	// Tags and Parties are the visibility of the row the value came from, the
	// per-property companions the P4 fence reads. Tags is nil when the row has
	// no evidence to classify it (an observation without evidence), which no
	// filtered reader may see.
	Tags    []string
	Parties []string
	// RowTags is the row classification of the observation the value came from
	// (observations.classification, ADR-0158 D1): tags that can only narrow who
	// sees the value — the fence is fence(Tags) AND fence(Tags ∪ RowTags), same
	// parties (D2). nil when the row carries none, and always for a knowledge
	// item's value (items carry their own classification in Tags).
	RowTags    []string
	EvidenceID string
	// Measurement is how an observation's value was measured (ADR-0161 D4),
	// shown with the current value; nil when not stated and for items. It
	// never ranks.
	Measurement *domain.MeasurementContext
	// Unit is the observation's stored unit (observations.unit, ADR-0161 D2):
	// "" when the row states none and for items. Shown, never ranked.
	Unit string
	// The row's clocks (ADR-0161 D5), read by the as-of candidate sets (D6):
	// LearnedAt is when Cambrian received the value (an observation's
	// learned_at, nil = unknown; an item value's resolution system_from),
	// AppliedAt when the row was written (created_at / system_from) and
	// MappingRevision the ingress mapping revision that wrote it (0 = none or
	// unknown). Current never ranks by them: the view decides which rows are
	// candidates, Current picks among them.
	LearnedAt       *time.Time
	AppliedAt       time.Time
	MappingRevision int
	// SourceRecordedAt is when the source itself recorded the value (D5; nil
	// = it gave none), read by the known view (D6 revision 7): the row counts
	// from it and the answer reports it. Never ranks.
	SourceRecordedAt *time.Time
	// HistoryLoad is whether the row's evidence came from a declared history
	// load (ADR-0192 D2; ENG-3292), read by the as-of history read.
	HistoryLoad bool
}

// Property is one property's current value: the winning candidate, and whether
// another source currently says something else (ADR-0149 D4: the losing values
// stay in history and the conflict is flagged).
type Property struct {
	Candidate
	Conflict bool
	// Confirmed is the latest time the winning source confirmed the object
	// (its last delivery about it, by learned_at) — the freshness clock of a
	// property that declares freshness (ADR-0161 D9); nil otherwise or when
	// unknown. Stale and Age are its verdict at an evaluation time (Freshen).
	Confirmed *time.Time
	Stale     bool
	Age       time.Duration
}

// State is an object's current state under its kind's declaration.
type State struct {
	// Props holds the declared properties that have a value of the declared type.
	Props map[string]Property
	// Extra holds undeclared properties of an OPEN kind (the table's extra jsonb).
	Extra map[string]Property
	// Cleared holds the declared properties with no value because every
	// source that gave one has since cleared it (ADR-0161 D6, typed absence):
	// the winning clear by the D6 order — "cleared at T (source S)".
	Cleared map[string]Property
}

// Current computes an object's state from its candidates (ADR-0149 D4). Pure,
// and independent of the candidates' order.
//
// For each property:
//   - a declared property considers only values of its declared type; a value
//     of another type stays in history, is not projected, and is reported by
//     the ontology's violations report;
//   - an undeclared property is kept (in Extra) only when the kind is open;
//   - the winner is the best by (authority rank, event time, id): with no
//     Authority every source ranks the same, so the latest by event time wins
//     and the id breaks a tie; with one, a listed source beats an unlisted one
//     and an earlier-listed source a later one;
//   - Conflict is set when another source's best value differs from the winner's;
//   - a series property (ADR-0161 D1) has no single current value and is never
//     projected (GetObject serves the series or a window summary, D6);
//   - a derived property's value comes only from its function's source
//     (domain.DerivedSource): a source value never replaces it (D1);
//   - a cleared row (domain.ValueTypeCleared, ADR-0161 D6 typed absence)
//     competes within its source like a value: a source whose best row is a
//     clear has no value and drops out, so its earlier values are neither the
//     winner nor an alternative; another source's value is untouched. When
//     every source cleared, the property has no value and State.Cleared
//     records the winning clear.
func Current(spec domain.KindSpec, cands []Candidate) State {
	byPred := map[string][]Candidate{}
	for _, c := range cands {
		byPred[c.Predicate] = append(byPred[c.Predicate], c)
	}
	st := State{Props: map[string]Property{}, Extra: map[string]Property{}, Cleared: map[string]Property{}}
	for pred, cs := range byPred {
		vs, declared := spec.Predicates[pred]
		switch {
		case declared:
			if vs.EffectiveTemporal() == domain.TemporalSeries {
				continue
			}
			derived := ""
			if vs.Origin.IsDerived() {
				derived = domain.DerivedSource(vs.Origin.Derived.Function)
			}
			var typed []Candidate
			for _, c := range cs {
				if ValueOrClear(vs, c) && (derived == "" || c.Source == derived) {
					typed = append(typed, c)
				}
			}
			if p, cleared, ok := pick(typed, vs.Authority); ok {
				st.Props[pred] = p
			} else if cleared != nil {
				st.Cleared[pred] = *cleared
			}
		case spec.Open:
			if p, _, ok := pick(cs, nil); ok {
				st.Extra[pred] = p
			}
		}
	}
	return st
}

// pick chooses the winner of one property's candidates and its conflict flag.
// With no source holding a value it reports ok=false and, when the sources
// cleared it, the winning clear.
func pick(cs []Candidate, authority []string) (Property, *Property, bool) {
	if len(cs) == 0 {
		return Property{}, nil, false
	}
	all := bestEachSource(cs, authority)
	best := liveSources(all)
	if len(best) == 0 { // every source's best row is a clear
		var win Candidate
		better := betterUnder(authority)
		first := true
		for _, c := range all {
			if first || better(c, win) {
				win, first = c, false
			}
		}
		return Property{}, &Property{Candidate: win}, false
	}
	sources := make([]string, 0, len(best))
	for s := range best {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	better := betterUnder(authority)
	var win Candidate
	for i, s := range sources {
		if c := best[s]; i == 0 || better(c, win) {
			win = c
		}
	}
	p := Property{Candidate: win}
	for _, s := range sources {
		if s != win.Source && !SameValue(best[s].Value, win.Value) {
			p.Conflict = true
		}
	}
	return p, nil, true
}

// BestBySource is each source's best candidate among cs (one property's
// candidates) under authority — the per-source values a conflict is judged
// between. GetObject shows the other sources' ones as alternatives. A source
// whose best row is a clear (ADR-0161 D6) holds no value and is left out, so
// pass its clears with its values (ValueOrClear).
func BestBySource(cs []Candidate, authority []string) map[string]Candidate {
	return liveSources(bestEachSource(cs, authority))
}

// bestEachSource is each source's best row, a clear included.
func bestEachSource(cs []Candidate, authority []string) map[string]Candidate {
	better := betterUnder(authority)
	out := map[string]Candidate{}
	for _, c := range cs {
		if cur, ok := out[c.Source]; !ok || better(c, cur) {
			out[c.Source] = c
		}
	}
	return out
}

// liveSources keeps the sources whose best row is a value.
func liveSources(best map[string]Candidate) map[string]Candidate {
	out := make(map[string]Candidate, len(best))
	for s, c := range best {
		if c.Value.Type != domain.ValueTypeCleared {
			out[s] = c
		}
	}
	return out
}

// ValueOrClear reports whether c is a candidate of the declared property vs:
// a value of its declared type, or a clear (ADR-0161 D6).
func ValueOrClear(vs domain.ValueSpec, c Candidate) bool {
	return c.Value.Type == vs.Type || c.Value.Type == domain.ValueTypeCleared
}

// betterUnder orders candidates by (authority rank, event time, the source's
// own order within one source, id).
func betterUnder(authority []string) func(a, b Candidate) bool {
	rank := func(c Candidate) int {
		for i, s := range authority {
			if s == c.Source {
				return i
			}
		}
		return len(authority)
	}
	return func(a, b Candidate) bool {
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		if !a.At.Equal(b.At) {
			return a.At.After(b.At)
		}
		if a.Source == b.Source && a.SourceOrder != b.SourceOrder {
			return sourceOrderLess(b.SourceOrder, a.SourceOrder)
		}
		return a.ID > b.ID
	}
}

// Same-time rows of one source (ENG-2666): a source's change log can stamp
// two changes with the same second (Odoo's mail_message.date), and the
// insert id follows delivery order, not the source's. So within one source,
// at equal event time, the source's own order decides before the id: a row
// whose source revision is a decimal number (the change id) orders by that
// number, and a row without one (a record read) counts as later than every
// numbered row, because a record read shows the record after the changes it
// logged at that time. LatestRowOrder is the same rule in SQL; across
// sources the id still decides (ADR-0161 D6: authority, event time, id).

// sourceOrderMaxDigits bounds a numeric source revision (numeric(38) in SQL).
const sourceOrderMaxDigits = 38

// SourceOrderOf is the SourceOrder of a source revision: its canonical
// decimal digits, or "" when it is not a decimal number of at most 38 digits.
func SourceOrderOf(rev string) string {
	if rev == "" || len(rev) > sourceOrderMaxDigits {
		return ""
	}
	for i := 0; i < len(rev); i++ {
		if rev[i] < '0' || rev[i] > '9' {
			return ""
		}
	}
	t := strings.TrimLeft(rev, "0")
	if t == "" {
		return "0"
	}
	return t
}

// sourceOrderLess reports whether source order a is earlier than b; "" (no
// number) is the latest.
func sourceOrderLess(a, b string) bool {
	switch {
	case a == b:
		return false
	case a == "":
		return false
	case b == "":
		return true
	case len(a) != len(b):
		return len(a) < len(b)
	}
	return a < b
}

// SourceOrderSQL renders the SQL form of SourceOrderOf over the typed row
// aliased a: its source revision as numeric, NULL when not a number.
func SourceOrderSQL(a string) string {
	return "(CASE WHEN " + a + ".source_revision ~ '^[0-9]{1,38}$' THEN " + a + ".source_revision::numeric END)"
}

// LatestRowOrder renders the ORDER BY of "a source's latest observation"
// over the observation aliased a: event time, then the source's own order
// (no number = latest), then id — the order betterUnder keeps within one
// source. Every read that picks a source's latest row uses it.
func LatestRowOrder(a string) string {
	return a + ".occurred_at DESC, " + SourceOrderSQL(a) + " DESC NULLS FIRST, " + a + ".id DESC"
}

// SameValue reports whether two typed values are equal (the predicate name is
// not part of the value).
func SameValue(a, b domain.StatementValue) bool {
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case "date":
		return a.Date.Equal(b.Date)
	case "number":
		return a.Number == b.Number
	case "entity":
		return a.EntityRef == b.EntityRef
	case domain.ValueTypeDecimal:
		return domain.DecimalsEqual(a.Decimal, b.Decimal) // 10.0 is 10.00
	case domain.ValueTypeGeometry:
		return a.Geometry == b.Geometry // canonical text
	default:
		return a.Text == b.Text
	}
}
