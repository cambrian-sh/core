package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Characteristics and conformance (ADR-0161 D3 [F13]).
//
// A property's validity bounds (ValueSpec Min/Max) REFUSE a value: it cannot
// be true. A specification limit does not: a part measured at 25.07 mm against
// an upper limit of 25.05 mm is a real, out-of-spec part, and refusing the
// reading would destroy exactly the data quality work needs. So specification
// limits live here, as characteristics: append-only, versioned records on a
// (kind, property) that judge a stored value and never gate its write.
//
// Open-core placement (ADR-0161 D13): core holds the vocabulary, the pure
// limit check on one characteristic (Characteristic.Judge) and the storage
// port (ConformanceStore). Choosing WHICH characteristic applies — the
// specificity order, validity at the measurement's event time, ambiguity,
// re-judging when an applicability input arrives late — is the premium
// evaluator, which writes its verdicts through this port.

// CharacteristicLevel is how specific a characteristic is. The levels and
// their order are data (DefaultSpecificityOrder); the kernel never branches on
// a level's name.
type CharacteristicLevel string

// The ADR-0161 D3 levels.
const (
	LevelApprovedDeviation   CharacteristicLevel = "approved_deviation"
	LevelCustomerRequirement CharacteristicLevel = "customer_requirement"
	LevelWorkOrder           CharacteristicLevel = "work_order"
	LevelLotSerial           CharacteristicLevel = "lot_serial"
	LevelPartRevision        CharacteristicLevel = "part_revision"
	LevelDefault             CharacteristicLevel = "default"
)

// DefaultSpecificityOrder is the declared specificity order of ADR-0161 D3,
// most specific first. An evaluator takes the order as a parameter; this is the
// order the ADR declares.
var DefaultSpecificityOrder = []CharacteristicLevel{
	LevelApprovedDeviation, LevelCustomerRequirement, LevelWorkOrder,
	LevelLotSerial, LevelPartRevision, LevelDefault,
}

// Valid reports whether l is one of the ADR-0161 D3 levels.
func (l CharacteristicLevel) Valid() bool {
	for _, k := range DefaultSpecificityOrder {
		if l == k {
			return true
		}
	}
	return false
}

// CharacteristicType is variable (a measured quantity) or attribute (a count
// of nonconformities, judged against the same limits).
type CharacteristicType string

// The characteristic types.
const (
	CharacteristicVariable  CharacteristicType = "variable"
	CharacteristicAttribute CharacteristicType = "attribute"
)

// SelectorVia says what an applicability selector reads about the measured
// object at the measurement's event time.
type SelectorVia string

// The selector sources (ADR-0161 D3: "resolved through confirmed links or
// properties of the measured object").
const (
	// SelectorLink: the measured object has a confirmed link Name to the
	// entity Value, holding at the event time.
	SelectorLink SelectorVia = "link"
	// SelectorProperty: the measured object's property Name had the text
	// value Value at the event time.
	SelectorProperty SelectorVia = "property"
)

// CharacteristicSelector is one applicability condition. A characteristic
// applies when ALL its selectors hold.
type CharacteristicSelector struct {
	Via   SelectorVia `json:"via"`
	Name  string      `json:"name"`
	Value string      `json:"value"`
}

// InputKey is how the selector's resolved input is named in an evaluation's
// Inputs ("link:produced_in", "property:revision").
func (s CharacteristicSelector) InputKey() string { return string(s.Via) + ":" + s.Name }

// ErrCharacteristicInvalid: a characteristic record is malformed.
var ErrCharacteristicInvalid = errors.New("characteristic invalid")

// ErrNotJudgeable: the value is not a number or decimal, so no limit can judge it.
var ErrNotJudgeable = errors.New("value cannot be judged against limits")

// Characteristic is one version of a specification on (Kind, Property). The
// record is append-only: a correction is a new Version of the same ID, the old
// version stays, and evaluations name the version they used.
type Characteristic struct {
	// ID is deterministic from the characteristic's identity (namespace, kind,
	// property, level, selectors — CharacteristicID); the store sets it.
	ID        string
	Namespace string
	Kind      string
	Property  string
	// Name is a person's label ("part.diameter rev C"); "" = kind.property.
	Name      string
	Level     CharacteristicLevel
	Selectors []CharacteristicSelector
	// Version is assigned by the store: 1 for the first record of an ID, then
	// one more per changed record.
	Version int
	// Target, LSL and USL are canonical decimal text ("" = not set), so the
	// limits compare exactly with decimal values (ADR-0161 D2).
	Target string
	LSL    string
	USL    string
	Type   CharacteristicType
	// ValidFrom/ValidTo bound the event times the version applies to; nil is
	// unbounded on that side. ValidTo is exclusive.
	ValidFrom *time.Time
	ValidTo   *time.Time
	// RecordedAt is when the version was recorded (set by the store when
	// zero); RecordedBy who recorded it.
	RecordedAt time.Time
	RecordedBy string
}

// Normalize validates c and canonicalises it in place: decimals to canonical
// text, selectors sorted, the type defaulted to variable.
func (c *Characteristic) Normalize() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrCharacteristicInvalid, fmt.Sprintf(format, a...))
	}
	if c.Namespace == "" {
		c.Namespace = "default"
	}
	if strings.TrimSpace(c.Kind) == "" || strings.TrimSpace(c.Property) == "" {
		return bad("kind and property are required")
	}
	if !c.Level.Valid() {
		return bad("level %q is not one of %v", c.Level, DefaultSpecificityOrder)
	}
	if c.Type == "" {
		c.Type = CharacteristicVariable
	}
	if c.Type != CharacteristicVariable && c.Type != CharacteristicAttribute {
		return bad("type %q is not variable or attribute", c.Type)
	}
	for _, f := range []*string{&c.Target, &c.LSL, &c.USL} {
		if *f == "" {
			continue
		}
		d, err := ParseDecimal(*f)
		if err != nil {
			return bad("limit %v", err)
		}
		*f = d
	}
	if c.Target == "" && c.LSL == "" && c.USL == "" {
		return bad("a characteristic needs a target or a limit")
	}
	if c.LSL != "" && c.USL != "" && cmpDecimal(c.LSL, c.USL) > 0 {
		return bad("LSL %s is above USL %s", c.LSL, c.USL)
	}
	if c.Target != "" && ((c.LSL != "" && cmpDecimal(c.Target, c.LSL) < 0) || (c.USL != "" && cmpDecimal(c.Target, c.USL) > 0)) {
		return bad("target %s is outside its limits", c.Target)
	}
	if c.ValidFrom != nil && c.ValidTo != nil && !c.ValidTo.After(*c.ValidFrom) {
		return bad("valid_to must be after valid_from")
	}
	if c.Level == LevelDefault && len(c.Selectors) > 0 {
		return bad("a default characteristic has no selectors")
	}
	if c.Level != LevelDefault && len(c.Selectors) == 0 {
		return bad("a %s characteristic needs at least one selector", c.Level)
	}
	seen := map[string]bool{}
	for _, s := range c.Selectors {
		if s.Via != SelectorLink && s.Via != SelectorProperty {
			return bad("selector via %q is not link or property", s.Via)
		}
		if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Value) == "" {
			return bad("a selector needs a name and a value")
		}
		if seen[s.InputKey()] {
			return bad("selector %s given twice", s.InputKey())
		}
		seen[s.InputKey()] = true
	}
	sort.Slice(c.Selectors, func(i, j int) bool { return c.Selectors[i].InputKey() < c.Selectors[j].InputKey() })
	c.ID = CharacteristicID(*c)
	return nil
}

// CharacteristicID is the deterministic identity of a characteristic
// (AGENTS.md §2.6): the same scope declared twice is the same characteristic,
// and a changed record is a new version of it.
func CharacteristicID(c Characteristic) string {
	sel := append([]CharacteristicSelector(nil), c.Selectors...)
	sort.Slice(sel, func(i, j int) bool { return sel[i].InputKey() < sel[j].InputKey() })
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s", c.Namespace, c.Kind, c.Property, c.Level)
	for _, s := range sel {
		fmt.Fprintf(h, "|%s=%s", s.InputKey(), s.Value)
	}
	return "chr_" + hex.EncodeToString(h.Sum(nil))[:24]
}

// SameSpec reports whether two versions say the same thing (limits, type,
// validity, name) — a re-record of an unchanged spec appends nothing.
func (c Characteristic) SameSpec(o Characteristic) bool {
	return c.ID == o.ID && c.Name == o.Name && c.Type == o.Type &&
		c.Target == o.Target && c.LSL == o.LSL && c.USL == o.USL &&
		timesEqual(c.ValidFrom, o.ValidFrom) && timesEqual(c.ValidTo, o.ValidTo)
}

func timesEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// AppliesAt reports whether the version is valid for an event at t.
func (c Characteristic) AppliesAt(t time.Time) bool {
	if c.ValidFrom != nil && t.Before(*c.ValidFrom) {
		return false
	}
	return c.ValidTo == nil || t.Before(*c.ValidTo)
}

// Label is how an evaluation names the version: "part.diameter rev C v1".
func (c Characteristic) Label() string {
	name := c.Name
	if name == "" {
		name = c.Kind + "." + c.Property
	}
	return fmt.Sprintf("%s v%d", name, c.Version)
}

// Ref is the version's reference as an evaluation records it.
func (c Characteristic) Ref() CharacteristicRef {
	return CharacteristicRef{ID: c.ID, Version: c.Version, Label: c.Label()}
}

// Judge checks v against the version's limits, inclusive on both sides (a
// value exactly on a limit is in spec). The comparison is exact: a decimal by
// its text, a number by its shortest decimal form (25.05 is 25.05, not the
// binary float nearest it). A target-only characteristic has no limit to
// exceed, so every value is in spec. Judging never refuses a value; only a
// value that is not a number or decimal is ErrNotJudgeable.
func (c Characteristic) Judge(v StatementValue) (ConformanceVerdict, error) {
	x, err := JudgedDecimal(v)
	if err != nil {
		return "", err
	}
	if c.LSL != "" && cmpDecimal(x, c.LSL) < 0 {
		return VerdictOutOfSpec, nil
	}
	if c.USL != "" && cmpDecimal(x, c.USL) > 0 {
		return VerdictOutOfSpec, nil
	}
	return VerdictInSpec, nil
}

// JudgedDecimal is the exact decimal text a value is judged as: a decimal's
// canonical text, a number's shortest round-trip decimal form.
func JudgedDecimal(v StatementValue) (string, error) {
	switch v.Type {
	case ValueTypeDecimal:
		d, err := ParseDecimal(v.Decimal)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrNotJudgeable, err)
		}
		return d, nil
	case "number":
		d, err := ParseDecimal(strconv.FormatFloat(v.Number, 'f', -1, 64))
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrNotJudgeable, err)
		}
		return d, nil
	}
	return "", fmt.Errorf("%w: type %q", ErrNotJudgeable, v.Type)
}

// cmpDecimal compares two canonical decimal texts; malformed text compares as 0
// (callers pass validated text only).
func cmpDecimal(a, b string) int {
	ra, ok1 := DecimalRat(a)
	rb, ok2 := DecimalRat(b)
	if !ok1 || !ok2 {
		return 0
	}
	return ra.Cmp(rb)
}

// ConformanceVerdict is an evaluation's outcome.
type ConformanceVerdict string

// The verdicts.
const (
	VerdictInSpec    ConformanceVerdict = "in_spec"
	VerdictOutOfSpec ConformanceVerdict = "out_of_spec"
	// VerdictAmbiguous: two or more equally specific characteristics apply;
	// the evaluation names them all and picks none (ADR-0161 D3: never guessed).
	VerdictAmbiguous ConformanceVerdict = "ambiguous"
	// VerdictNotApplicable: characteristics exist on the property but none
	// applies any more (recorded only when re-judging replaces an earlier
	// verdict, so a withdrawn applicability input is visible).
	VerdictNotApplicable ConformanceVerdict = "not_applicable"
)

// CharacteristicRef names one characteristic version.
type CharacteristicRef struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Label   string `json:"label"`
}

// ConformanceEvaluation is one judgement of one stored observation. Append-only:
// re-judging records a new evaluation that Supersedes the previous one, and the
// previous one is kept.
type ConformanceEvaluation struct {
	// ID is deterministic (ConformanceEvaluationID): recording the same
	// judgement again is a no-op.
	ID        string
	Namespace string
	EntityID  string
	Kind      string
	Property  string
	// ObservationRef is the judged observation's source_ref; EvidenceID its
	// evidence (the ADR-0137 erasure cascade deletes evaluations by it, D12).
	ObservationRef string
	EvidenceID     EvidenceID
	// Value is the judged value as exact decimal text; ObservedAt the
	// observation's event time.
	Value      string
	ObservedAt time.Time
	Verdict    ConformanceVerdict
	// Characteristic is the version that judged (zero on ambiguous and
	// not_applicable); Candidates the equally specific versions of an
	// ambiguous verdict.
	Characteristic CharacteristicRef
	Candidates     []CharacteristicRef
	// Inputs are the applicability inputs used ("link:produced_in" →
	// "work_order/WO-9", "property:revision" → "C").
	Inputs map[string]string
	// Supersedes is the evaluation this one replaces ("" = the first).
	Supersedes  string
	EvaluatedAt time.Time
}

// ConformanceEvaluationID derives an evaluation's identity from what it says
// and what it replaces, so A → B → A records three rows, and a replay of any
// one of them records nothing.
func ConformanceEvaluationID(e ConformanceEvaluation) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%d|%s", e.Namespace, e.ObservationRef, e.Verdict, e.Characteristic.ID,
		e.Characteristic.Version, e.Supersedes)
	cands := make([]string, 0, len(e.Candidates))
	for _, c := range e.Candidates {
		cands = append(cands, fmt.Sprintf("%s@%d", c.ID, c.Version))
	}
	sort.Strings(cands)
	fmt.Fprintf(h, "|%s", strings.Join(cands, ","))
	keys := make([]string, 0, len(e.Inputs))
	for k := range e.Inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "|%s=%s", k, e.Inputs[k])
	}
	return "cev_" + hex.EncodeToString(h.Sum(nil))[:24]
}

// SameJudgement reports whether two evaluations say the same thing about the
// same observation (verdict, version, candidates, inputs) — re-judging records
// a new evaluation only when they differ.
func (e ConformanceEvaluation) SameJudgement(o ConformanceEvaluation) bool {
	a, b := e, o
	a.Supersedes, b.Supersedes = "", ""
	return a.ObservationRef == b.ObservationRef && ConformanceEvaluationID(a) == ConformanceEvaluationID(b)
}

// Label is the evaluation as a person reads it: "out_of_spec (part.diameter rev C v1)".
func (e ConformanceEvaluation) Label() string {
	switch {
	case e.Characteristic.ID != "":
		return fmt.Sprintf("%s (%s)", e.Verdict, e.Characteristic.Label)
	case len(e.Candidates) > 0:
		ls := make([]string, 0, len(e.Candidates))
		for _, c := range e.Candidates {
			ls = append(ls, c.Label)
		}
		return fmt.Sprintf("%s (%s)", e.Verdict, strings.Join(ls, ", "))
	}
	return string(e.Verdict)
}

// ConformanceStore is the conformance storage port (ADR-0161 D3, D13): core
// stores characteristics and evaluations; the premium evaluator decides and
// writes through it. It serves no principal directly: principals read an
// evaluation only beside the observation it judges, through the fenced object
// read (Objects.GetObject), and characteristics through the operator plane.
type ConformanceStore interface {
	// RecordCharacteristic normalises c and appends it as the next version of
	// its ID; a record identical to the latest version appends nothing and
	// returns that version (a retry is safe).
	RecordCharacteristic(ctx context.Context, c Characteristic) (Characteristic, error)
	// Characteristics returns every version of the characteristics on
	// (kind, property) in the namespace, by ID then version; property ""
	// returns the kind's, kind "" every one in the namespace.
	Characteristics(ctx context.Context, namespace, kind, property string) ([]Characteristic, error)
	// RecordEvaluation appends e (its ID derived when empty); a replay of the
	// same evaluation returns inserted=false.
	RecordEvaluation(ctx context.Context, e ConformanceEvaluation) (inserted bool, err error)
	// LatestEvaluations returns the latest evaluation of each judged
	// observation of the entity, by property then observation.
	LatestEvaluations(ctx context.Context, namespace, entityID string) ([]ConformanceEvaluation, error)
	// Evaluations returns every evaluation of one observation, oldest first.
	Evaluations(ctx context.Context, namespace, observationRef string) ([]ConformanceEvaluation, error)
}
