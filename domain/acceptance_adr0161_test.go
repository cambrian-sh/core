package domain

// Acceptance tests of ADR-0161 (operations brain data foundation) that belong to
// the domain package — written before the feature code (M1-T1, ENG-2318; working
// procedure: tests written and agreed before code). Each test's name carries its
// acceptance-test ID. A test whose behaviour does not exist yet skips naming the
// M1 ticket that turns it green; with CAMBRIAN_ACCEPTANCE_RED=1 it runs on and
// fails for the missing behaviour instead (see m1Pending).
//
// Fixtures that need fields ValueSpec does not have yet are declared as JSON and
// decoded STRICTLY (m1StrictKinds): today the decode itself fails naming the
// unknown field, which is the right failure; once the field exists the same
// fixture feeds the real assertion below it unchanged.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// m1RedEnv switches every pending acceptance test of this package from "skip"
// to "run and fail on the missing behaviour".
const m1RedEnv = "CAMBRIAN_ACCEPTANCE_RED"

// m1Pending skips a test whose behaviour belongs to a later M1 ticket, naming
// it, unless CAMBRIAN_ACCEPTANCE_RED=1.
func m1Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv(m1RedEnv) == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// m1RequireField fails when struct type of v has no field named name — the
// cheapest honest "the API is missing" failure that still compiles.
func m1RequireField(t *testing.T, v any, name string) {
	t.Helper()
	if _, ok := reflect.TypeOf(v).FieldByName(name); !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
}

// m1StrictKinds decodes kind declarations refusing unknown fields, so a fixture
// that uses an ADR-0161 D1 field fails today at the decode.
func m1StrictKinds(t *testing.T, doc string) []KindSpec {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(doc)))
	dec.DisallowUnknownFields()
	var out []KindSpec
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("kind declaration does not decode (ADR-0161 D1 field missing?): %v", err)
	}
	return out
}

// U7 A value outside Min/Max is refused; a value outside LSL/USL is stored and
// flagged (D3).
func TestA1_U7_MinMaxRefusesSpecLimitsFlag(t *testing.T) {
	lo, hi := 0.0, 100.0
	reg, err := NewKindRegistry([]KindSpec{{Kind: "part", Predicates: map[string]ValueSpec{
		"diameter": {Type: "number", Min: &lo, Max: &hi},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Validity bounds refuse (already true today; D1 keeps Min/Max as refusals).
	if err := reg.ValidateValues("part", []StatementValue{{Predicate: "diameter", Type: "number", Number: 150}}); !errors.Is(err, ErrKindRefused) {
		t.Fatalf("150 outside Max 100: err = %v, want ErrKindRefused", err)
	}
	// A value inside Min/Max but outside the specification limits is NOT refused.
	if err := reg.ValidateValues("part", []StatementValue{{Predicate: "diameter", Type: "number", Number: 25.07}}); err != nil {
		t.Fatalf("25.07 inside Min/Max must be admitted whatever its spec limits: %v", err)
	}

	// The specification limits judge the admitted value: with a characteristic
	// {target 25.00, LSL 24.95, USL 25.05} on (part, diameter), 25.07 is
	// out_of_spec, the evaluation names the characteristic version and the
	// applicability inputs, and the value stays admitted (ValidateValues above).
	c := Characteristic{Kind: "part", Property: "diameter", Name: "part.diameter rev C", Level: LevelPartRevision,
		Selectors: []CharacteristicSelector{{Via: SelectorProperty, Name: "revision", Value: "C"}},
		Target:    "25.00", LSL: "24.95", USL: "25.05"}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	c.Version = 1
	verdict, err := c.Judge(StatementValue{Predicate: "diameter", Type: "number", Number: 25.07})
	if err != nil {
		t.Fatal(err)
	}
	if verdict != VerdictOutOfSpec {
		t.Fatalf("25.07 against USL 25.05: verdict %s, want out_of_spec", verdict)
	}
	ev := ConformanceEvaluation{Namespace: "default", EntityID: "part/P-1", Kind: "part", Property: "diameter",
		ObservationRef: "ingress:x:r1:part/P-1:diameter@r1", Value: "25.07", Verdict: verdict,
		Characteristic: c.Ref(), Inputs: map[string]string{"property:revision": "C"}}
	if ev.Characteristic.Version != 1 || ev.Characteristic.Label != "part.diameter rev C v1" {
		t.Fatalf("evaluation names %+v, want part.diameter rev C v1", ev.Characteristic)
	}
	if got := ev.Label(); got != "out_of_spec (part.diameter rev C v1)" {
		t.Fatalf("evaluation label %q", got)
	}
	m1RequireField(t, ConformanceEvaluation{}, "Inputs")
	// A limit is never a refusal: the store port has no "refuse" verdict.
	if err := reg.ValidateValues("part", []StatementValue{{Predicate: "diameter", Type: "number", Number: 25.07}}); err != nil {
		t.Fatalf("an out-of-spec value must stay admitted: %v", err)
	}
}

// U8 Measurement context validates (n > 0, spread >= 0, known statistic names,
// uncertainty kind) (D4).
func TestA1_U8_MeasurementContextValidates(t *testing.T) {
	m1RequireField(t, Observation{}, "Measurement")
	for _, c := range []struct {
		name string
		m    *MeasurementContext
		want string // "" = valid; else a substring of the refusal
	}{
		{"n zero", &MeasurementContext{N: 0}, "n must be > 0"},
		{"negative spread", &MeasurementContext{N: 5, Spread: -0.1}, "spread must be >= 0"},
		{"unknown statistic", &MeasurementContext{N: 5, Statistic: "median_of_means"}, "unknown statistic"},
		{"unknown uncertainty kind", &MeasurementContext{N: 1, Uncertainty: 0.01, UncertaintyKind: "?"}, "unknown uncertainty kind"},
		{"uncertainty without kind", &MeasurementContext{N: 1, Uncertainty: 0.01}, "unknown uncertainty kind"},
		{"detection limits reversed", &MeasurementContext{N: 1, DetectionLow: ptrF(2), DetectionHigh: ptrF(1)}, "detection_low"},
		{"valid full", &MeasurementContext{N: 60, Spread: 0.02, Statistic: "mean", Window: time.Minute,
			Instrument: "gauge/G7", Uncertainty: 0.004, UncertaintyKind: "expanded_k2"}, ""},
		{"nil context", nil, ""},
	} {
		err := c.m.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused %v, want valid", c.name, err)
		case c.want != "" && (err == nil || !errors.Is(err, ErrMeasurementInvalid) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: Validate = %v, want a refusal containing %q", c.name, err, c.want)
		}
	}
	// The unknown-statistic refusal names the known ones.
	if err := (&MeasurementContext{N: 5, Statistic: "median_of_means"}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "known: last, max, mean, median, min, stddev, sum") {
		t.Errorf("unknown statistic refusal = %v, want the known names listed", err)
	}
}

func ptrF(f float64) *float64 { return &f }

// U12 Ontology change classes: adding D1 fields to an unpopulated property is
// non-breaking; changing temporal, quantity kind, unit or origin of a populated
// property, or adding a unit to a populated property, is breaking and refused;
// the classifier covers every new field (D1) [F10].
func TestA1_U12_ClassifierCoversEveryD1Field(t *testing.T) {
	for _, f := range []string{"Temporal", "Origin", "Aggregation", "Quantity", "Freshness"} {
		m1RequireField(t, ValueSpec{}, f)
	}
	// Owner resolution (2026-11-20, M1-T1): the classifier takes a "populated"
	// flag supplied by the ontology apply step (internal/ontology knows whether
	// the property has rows); the pure classifier stays pure. Both cases are
	// tested: populated -> breaking (and the apply step refuses it, no migration
	// path in this ADR), unpopulated -> non-breaking.
	plain := `[{"kind":"part","predicates":{"diameter":{"type":"number"}}}]`
	series := `[{"kind":"part","predicates":{"diameter":{"type":"number","temporal":"series"}}}]`
	withMM := `[{"kind":"part","predicates":{"diameter":{"type":"number","quantity":{"kind":"length","unit":"mm"}}}}]`
	withIn := `[{"kind":"part","predicates":{"diameter":{"type":"number","quantity":{"kind":"length","unit":"in"}}}}]`
	withMass := `[{"kind":"part","predicates":{"diameter":{"type":"number","quantity":{"kind":"mass","unit":"kg"}}}}]`
	derived := `[{"kind":"part","predicates":{"diameter":{"type":"number","origin":{"derived":{"function":"mean@1","inputs":["d1","d2"]}}}}}]`
	cases := []struct {
		name, cur, next string
		populated       bool
		want            OntologyChangeClass
	}{
		{"add temporal, unpopulated", plain, series, false, ChangeAdditive},
		{"add temporal, populated", plain, series, true, ChangeBreaking},
		{"change temporal, populated", series, plain, true, ChangeBreaking},
		{"add unit, unpopulated", plain, withMM, false, ChangeAdditive},
		{"add unit, populated", plain, withMM, true, ChangeBreaking},
		{"change unit, populated", withMM, withIn, true, ChangeBreaking},
		{"change quantity kind, populated", withMM, withMass, true, ChangeBreaking},
		{"add origin derived, unpopulated", plain, derived, false, ChangeAdditive},
		{"change origin, populated", plain, derived, true, ChangeBreaking},
		{"add aggregation, populated", plain, `[{"kind":"part","predicates":{"diameter":{"type":"number","aggregation":"non_additive"}}}]`, true, ChangeAdditive},
		{"add freshness, populated", plain, `[{"kind":"part","predicates":{"diameter":{"type":"number","freshness":"24h"}}}]`, true, ChangeAdditive},
	}
	for _, c := range cases {
		cur, next := m1StrictKinds(t, c.cur), m1StrictKinds(t, c.next)
		got := MaxChangeClass(m1ClassifyWithPopulated(OntologyDoc{Kinds: cur}, OntologyDoc{Kinds: next}, c.populated))
		if got != c.want {
			t.Errorf("%s: class %s, want %s", c.name, got, c.want)
		}
	}
	// Apply side (internal/ontology, same ticket): Ontology.Apply passes the
	// populated flag per (kind, property) from the object table / observations;
	// a breaking result is refused naming the field.
}

// m1ClassifyWithPopulated is where U12 calls the classifier with the populated
// flag: the populated-aware form, every property reported as populated or not.
// Test-only.
func m1ClassifyWithPopulated(cur, next OntologyDoc, populated bool) []OntologyChange {
	return ClassifyOntologyChangeWith(cur, next, func(string, string) bool { return populated })
}
