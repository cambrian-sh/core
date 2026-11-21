package domain

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// Property dimensions (ADR-0161 D1): independent declarations on a ValueSpec
// that say how a property's values behave over time, where they come from,
// what may be added up, what they measure and how old the winning value may
// be. Each is optional; a spec that sets none behaves exactly as before.

// Temporal behaviours (ValueSpec.Temporal).
const (
	// TemporalState: the property has one current value (the default, "").
	TemporalState = "state"
	// TemporalSeries: a stream of readings with no single current value; the
	// object row never carries it and list queries may not filter, sort or
	// group on it (GetObject serves the series or a window summary, D6).
	TemporalSeries = "series"
	// TemporalBalance: a level (stock on hand, an account balance) — a state
	// whose sums are meaningful only across its declared dimensions (D9).
	TemporalBalance = "balance"
)

// Aggregation classes (Aggregation.Class).
const (
	AggregationAdditive     = "additive"
	AggregationSemiAdditive = "semi_additive"
	AggregationNonAdditive  = "non_additive"
)

// DerivedSourcePrefix starts the source of a derived value: a value a declared
// function computed is written with source "derived:<function@version>"
// (DerivedSource). A derived property's current value comes only from it.
const DerivedSourcePrefix = "derived:"

// DerivedSource is the source a derived property's values carry.
func DerivedSource(function string) string { return DerivedSourcePrefix + function }

// PropertyOrigin says where a property's values come from. nil or an empty
// origin = source (written by sources through mappings).
type PropertyOrigin struct {
	// Derived, when set, makes the property computed by a declared function:
	// a mapping may not target it and a source value never replaces it.
	Derived *DerivedOrigin `json:"derived,omitempty"`
}

// DerivedOrigin names the function computing a derived property.
type DerivedOrigin struct {
	// Function is "<name>@<version>" ("margin@1").
	Function string `json:"function"`
	// Inputs are the properties the function reads.
	Inputs []string `json:"inputs,omitempty"`
}

// IsDerived reports whether o makes its property derived.
func (o *PropertyOrigin) IsDerived() bool { return o != nil && o.Derived != nil }

// Aggregation is what may be summed (ADR-0161 D1, D9). In JSON it is either a
// class name ("additive", "non_additive") or {"semi_additive": [dimensions]}.
type Aggregation struct {
	Class string
	// Dimensions are the properties a semi_additive value may be summed
	// across (warehouse, product); empty for the other classes.
	Dimensions []string
}

// MarshalJSON writes the class name, or {"semi_additive": [...]}.
func (a Aggregation) MarshalJSON() ([]byte, error) {
	if a.Class == AggregationSemiAdditive {
		return json.Marshal(map[string][]string{AggregationSemiAdditive: a.Dimensions})
	}
	return json.Marshal(a.Class)
}

// UnmarshalJSON reads either form.
func (a *Aggregation) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*a = Aggregation{Class: s}
		return nil
	}
	var m map[string][]string
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("aggregation: want a class name or {\"semi_additive\": [dimensions]}: %w", err)
	}
	dims, ok := m[AggregationSemiAdditive]
	if !ok || len(m) != 1 {
		return fmt.Errorf("aggregation: the object form takes exactly the key %q", AggregationSemiAdditive)
	}
	*a = Aggregation{Class: AggregationSemiAdditive, Dimensions: dims}
	return nil
}

// Quantity is what a number measures: a quantity kind, the unit values are
// stored in, and reference conditions (a pressure's gauge/absolute basis, a
// volume's temperature). Core holds names only; the unit catalogue and
// conversions are premium (ADR-0161 D2, D13).
// Quantity kinds the D9 additivity checks read (ADR-0161 D9): the names of
// the quantity vocabulary whose values do not add up as plain numbers.
const (
	// QuantityKindRatio: a ratio (a share, a rate, a yield) — never summed,
	// never averaged across objects.
	QuantityKindRatio = "ratio"
	// QuantityKindThermodynamicTemperature: a temperature on an absolute
	// scale — never summed.
	QuantityKindThermodynamicTemperature = "thermodynamic_temperature"
	// QuantityKindCurrency: a money amount — summed only within one currency
	// (the unit each value carries).
	QuantityKindCurrency = "currency"
)

type Quantity struct {
	Kind      string            `json:"kind"`
	Unit      string            `json:"unit,omitempty"`
	Reference map[string]string `json:"reference,omitempty"`
}

// Property measurement uncertainty kinds (PropertyUncertainty.Kind, ADR-0164 D1).
const (
	// PropertyUncertaintyStandard: a standard uncertainty (one standard
	// deviation of the measurement).
	PropertyUncertaintyStandard = "standard"
	// PropertyUncertaintyExpanded: an expanded uncertainty U = k * u with its
	// coverage factor k.
	PropertyUncertaintyExpanded = "expanded"
	// PropertyUncertaintyTolerance: a tolerance half-width (the value lies
	// within plus or minus Value).
	PropertyUncertaintyTolerance = "tolerance"
)

// PropertyUncertainty is a property's declared measurement uncertainty
// (ADR-0164 D1): how far a stored value may be from the true one because of
// how it was measured. Value is in the property's unit; K is the coverage
// factor of an expanded uncertainty and zero for the other kinds.
type PropertyUncertainty struct {
	Kind  string  `json:"kind"`
	Value float64 `json:"value"`
	K     float64 `json:"k,omitempty"`
}

// validate refuses an uncertainty that cannot be read: an unknown kind, a
// value that is not a positive finite number, a coverage factor missing on an
// expanded uncertainty or present on another kind.
func (u *PropertyUncertainty) validate() error {
	switch u.Kind {
	case PropertyUncertaintyStandard, PropertyUncertaintyTolerance:
		if u.K != 0 {
			return fmt.Errorf("a coverage factor k is only valid on an expanded uncertainty, not %q", u.Kind)
		}
	case PropertyUncertaintyExpanded:
		if !(u.K > 0) || math.IsInf(u.K, 0) {
			return fmt.Errorf("an expanded uncertainty names its coverage factor k > 0")
		}
	default:
		return fmt.Errorf("unknown measurement uncertainty kind %q (standard, expanded, tolerance)", u.Kind)
	}
	if !(u.Value > 0) || math.IsInf(u.Value, 0) {
		return fmt.Errorf("a measurement uncertainty is a positive finite number in the property's unit (got %v)", u.Value)
	}
	return nil
}

// IsNumeric reports whether the spec declares a number or a decimal — the
// types aggregation, quantity and the numeric metrics apply to.
func (v ValueSpec) IsNumeric() bool { return v.Type == "number" || v.Type == ValueTypeDecimal }

// EffectiveTemporal is the spec's temporal behaviour with the default spelled out.
func (v ValueSpec) EffectiveTemporal() string {
	if v.Temporal == "" {
		return TemporalState
	}
	return v.Temporal
}

// EffectiveAggregation is what may be summed. A number property whose
// declaration carries no aggregation reads "additive": every number declared
// before ADR-0161 keeps working sum/avg (D11), and so does a boot declaration
// (code, config) that names none. A number property a namespace change
// declares after ADR-0161 gets "non_additive" written into its declaration
// (StampNewNumberAggregation). Non-number properties are non_additive.
func (v ValueSpec) EffectiveAggregation() Aggregation {
	if v.Aggregation != nil {
		return *v.Aggregation
	}
	if v.Type == "number" {
		return Aggregation{Class: AggregationAdditive}
	}
	// A decimal is new with ADR-0161, so it has no legacy sums to keep working:
	// it reads non_additive unless declared (D1: new numbers are non_additive).
	return Aggregation{Class: AggregationNonAdditive}
}

// validateDimensions checks one predicate's D1 fields (NewKindRegistry).
func validateDimensions(kind, pred string, v ValueSpec, preds map[string]ValueSpec) error {
	where := fmt.Sprintf("kind registry: %s/%s", kind, pred)
	switch v.Temporal {
	case "", TemporalState, TemporalSeries:
	case TemporalBalance:
		if !v.IsNumeric() {
			return fmt.Errorf("%s: temporal %q needs a number or decimal property, not %q", where, v.Temporal, v.Type)
		}
	default:
		return fmt.Errorf("%s: unknown temporal %q (state, series, balance)", where, v.Temporal)
	}
	if v.Origin != nil && v.Origin.Derived != nil {
		d := v.Origin.Derived
		name, version, ok := strings.Cut(d.Function, "@")
		if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(version) == "" {
			return fmt.Errorf("%s: a derived origin names its function as <name>@<version>, got %q", where, d.Function)
		}
		for _, in := range d.Inputs {
			if in == pred {
				return fmt.Errorf("%s: a derived property cannot be its own input", where)
			}
		}
	}
	if a := v.Aggregation; a != nil {
		if !v.IsNumeric() {
			return fmt.Errorf("%s: an aggregation is only valid on a number or decimal property, not %q", where, v.Type)
		}
		switch a.Class {
		case AggregationAdditive, AggregationNonAdditive:
			if len(a.Dimensions) > 0 {
				return fmt.Errorf("%s: aggregation %q takes no dimensions", where, a.Class)
			}
		case AggregationSemiAdditive:
			if len(a.Dimensions) == 0 {
				return fmt.Errorf("%s: semi_additive names the dimensions it may be summed across", where)
			}
			for _, dim := range a.Dimensions {
				if dim == pred {
					return fmt.Errorf("%s: semi_additive cannot name the property itself as a dimension", where)
				}
				if _, ok := preds[dim]; !ok {
					return fmt.Errorf("%s: semi_additive dimension %q is not a declared property", where, dim)
				}
			}
			if hasDuplicate(a.Dimensions) {
				return fmt.Errorf("%s: semi_additive names a dimension twice", where)
			}
		default:
			return fmt.Errorf("%s: unknown aggregation %q (additive, semi_additive, non_additive)", where, a.Class)
		}
	}
	if q := v.Quantity; q != nil {
		if !v.IsNumeric() {
			return fmt.Errorf("%s: a quantity is only valid on a number or decimal property, not %q", where, v.Type)
		}
		if strings.TrimSpace(q.Kind) == "" {
			return fmt.Errorf("%s: a quantity names its kind (length, mass, temperature, …)", where)
		}
	}
	if u := v.MeasurementUncertainty; u != nil {
		if !v.IsNumeric() {
			return fmt.Errorf("%s: a measurement uncertainty is only valid on a number or decimal property, not %q", where, v.Type)
		}
		if err := u.validate(); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
	}
	if v.Freshness != "" {
		d, err := time.ParseDuration(v.Freshness)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s: freshness %q is not a positive duration (e.g. \"24h\")", where, v.Freshness)
		}
	}
	return nil
}

func hasDuplicate(xs []string) bool {
	seen := map[string]bool{}
	for _, x := range xs {
		if seen[x] {
			return true
		}
		seen[x] = true
	}
	return false
}

// StampNewNumberAggregation writes "non_additive" into every number property
// of next that prev does not declare and that names no aggregation (ADR-0161
// D1: new numbers are non_additive). A property prev declares and next
// restates without an aggregation keeps prev's (so restating a kind never
// flips it). Returns a copy; prev and next are not modified. Called where a
// namespace change is persisted (Ontology.Apply, also behind approved drafts);
// boot declarations from code and config are not stamped — their author
// states an aggregation explicitly.
func StampNewNumberAggregation(prev, next OntologyDoc) OntologyDoc {
	prevKinds := map[string]KindSpec{}
	for _, k := range prev.Kinds {
		prevKinds[k.Kind] = k
	}
	out := OntologyDoc{Relations: next.Relations, Kinds: make([]KindSpec, len(next.Kinds))}
	for i, k := range next.Kinds {
		preds := make(map[string]ValueSpec, len(k.Predicates))
		for p, v := range k.Predicates {
			if v.IsNumeric() && v.Aggregation == nil {
				if pv, ok := prevKinds[k.Kind].Predicates[p]; ok {
					v.Aggregation = pv.Aggregation // nil stays nil: declared before ADR-0161
				} else {
					v.Aggregation = &Aggregation{Class: AggregationNonAdditive}
				}
			}
			preds[p] = v
		}
		k.Predicates = preds
		out.Kinds[i] = k
	}
	return out
}

// PropertySpec returns the declaration that governs an observation of
// predicate about entityID — the same lookup the typed writer validates with:
// the entity's object kind (its id stem) when one is declared, otherwise the
// reserved ObservationKind. false when neither declares the predicate (an open
// kind's undeclared predicate included). Mapping-side unit conversion reads the
// property's storage unit through it (ADR-0161 D2).
func (r *KindRegistry) PropertySpec(entityID, predicate string) (ValueSpec, bool) {
	if r == nil {
		return ValueSpec{}, false
	}
	if obj, ok := r.ObjectKind(entityID); ok {
		v, declared := obj.Predicates[predicate]
		return v, declared
	}
	if spec, ok := r.kinds[ObservationKind]; ok {
		v, declared := spec.Predicates[predicate]
		return v, declared
	}
	return ValueSpec{}, false
}

// CheckObservationUnit refuses a typed row whose unit contradicts its
// property's declared storage unit (ADR-0161 D2): a declared Quantity.Unit
// means "values are stored in this unit", so a row in another unit was not
// converted where it should have been — at the mapping, which owns the unit
// catalogue (D13). Core cannot convert; it only refuses the contradiction.
//
// Allowed: a row with no unit ("" — none stated, as every row written before
// ADR-0161), a row in the declared unit, and any unit on a property that
// declares none — count-like values are stored in their source unit (D2 [F12]:
// packaging conversions are never applied at ingest), so such a property
// declares a quantity kind without a storage unit.
func CheckObservationUnit(spec ValueSpec, unit string) error {
	if unit == "" || spec.Quantity == nil || spec.Quantity.Unit == "" || unit == spec.Quantity.Unit {
		return nil
	}
	return fmt.Errorf("unit %q, but the property stores %s in %q — convert at the mapping: %w",
		unit, spec.Quantity.Kind, spec.Quantity.Unit, ErrKindRefused)
}
