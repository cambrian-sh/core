package domain

import (
	"errors"
	"testing"
	"time"
)

func TestCharacteristic_JudgeInclusiveExactLimits(t *testing.T) {
	c := Characteristic{Kind: "part", Property: "diameter", Level: LevelDefault, LSL: "24.95", USL: "25.05"}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		v    StatementValue
		want ConformanceVerdict
	}{
		{StatementValue{Type: "number", Number: 24.94}, VerdictOutOfSpec},
		{StatementValue{Type: "number", Number: 24.95}, VerdictInSpec},
		{StatementValue{Type: "number", Number: 25.00}, VerdictInSpec},
		{StatementValue{Type: "number", Number: 25.05}, VerdictInSpec}, // not the float above 25.05
		{StatementValue{Type: "number", Number: 25.0500001}, VerdictOutOfSpec},
		{StatementValue{Type: ValueTypeDecimal, Decimal: "25.050"}, VerdictInSpec},
		{StatementValue{Type: ValueTypeDecimal, Decimal: "25.0500000000000000001"}, VerdictOutOfSpec},
	} {
		got, err := c.Judge(tc.v)
		if err != nil || got != tc.want {
			t.Errorf("Judge(%+v) = %s, %v; want %s", tc.v, got, err, tc.want)
		}
	}
	if _, err := c.Judge(StatementValue{Type: "text", Text: "x"}); !errors.Is(err, ErrNotJudgeable) {
		t.Errorf("a text value: err = %v, want ErrNotJudgeable", err)
	}
	usl := Characteristic{Kind: "part", Property: "d", Level: LevelDefault, USL: "1"}
	target := Characteristic{Kind: "part", Property: "d", Level: LevelDefault, Target: "1"}
	for _, c := range []*Characteristic{&usl, &target} {
		if err := c.Normalize(); err != nil {
			t.Fatal(err)
		}
	}
	if v, _ := usl.Judge(StatementValue{Type: "number", Number: -1e9}); v != VerdictInSpec {
		t.Errorf("USL-only, far below: %s", v)
	}
	if v, _ := usl.Judge(StatementValue{Type: "number", Number: 1.5}); v != VerdictOutOfSpec {
		t.Errorf("USL-only, above: %s", v)
	}
	if v, _ := target.Judge(StatementValue{Type: "number", Number: 99}); v != VerdictInSpec {
		t.Errorf("target-only: %s, want in_spec (no limit to exceed)", v)
	}
}

func TestCharacteristic_NormalizeRefusesMalformed(t *testing.T) {
	sel := []CharacteristicSelector{{Via: SelectorLink, Name: "produced_in", Value: "work_order/WO-9"}}
	for name, c := range map[string]Characteristic{
		"no kind":             {Property: "d", Level: LevelDefault, USL: "1"},
		"unknown level":       {Kind: "k", Property: "d", Level: "urgent", USL: "1"},
		"no limit":            {Kind: "k", Property: "d", Level: LevelDefault},
		"bad decimal":         {Kind: "k", Property: "d", Level: LevelDefault, USL: "1e3"},
		"LSL above USL":       {Kind: "k", Property: "d", Level: LevelDefault, LSL: "2", USL: "1"},
		"target outside":      {Kind: "k", Property: "d", Level: LevelDefault, LSL: "1", USL: "2", Target: "3"},
		"default w/ selector": {Kind: "k", Property: "d", Level: LevelDefault, USL: "1", Selectors: sel},
		"WO w/o selector":     {Kind: "k", Property: "d", Level: LevelWorkOrder, USL: "1"},
		"bad via":             {Kind: "k", Property: "d", Level: LevelWorkOrder, USL: "1", Selectors: []CharacteristicSelector{{Via: "x", Name: "a", Value: "b"}}},
		"bad type":            {Kind: "k", Property: "d", Level: LevelDefault, USL: "1", Type: "fuzzy"},
	} {
		c := c
		if err := c.Normalize(); !errors.Is(err, ErrCharacteristicInvalid) {
			t.Errorf("%s: err = %v, want ErrCharacteristicInvalid", name, err)
		}
	}
}

func TestCharacteristic_IDIsDeterministicAndVersionIndependent(t *testing.T) {
	a := Characteristic{Kind: "part", Property: "diameter", Level: LevelWorkOrder, USL: "25.05",
		Selectors: []CharacteristicSelector{
			{Via: SelectorProperty, Name: "revision", Value: "C"},
			{Via: SelectorLink, Name: "produced_in", Value: "work_order/WO-9"}}}
	b := a
	b.Selectors = []CharacteristicSelector{a.Selectors[1], a.Selectors[0]}
	b.USL = "25.10" // a new version of the same characteristic
	if err := a.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := b.Normalize(); err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("ids %q / %q: same scope must be the same characteristic", a.ID, b.ID)
	}
	if a.SameSpec(b) {
		t.Fatal("a changed USL is a changed spec")
	}
	c := a
	c.Selectors = []CharacteristicSelector{{Via: SelectorLink, Name: "produced_in", Value: "work_order/WO-10"}}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	if c.ID == a.ID {
		t.Fatal("another work order is another characteristic")
	}
}

func TestCharacteristic_AppliesAt(t *testing.T) {
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	c := Characteristic{ValidFrom: &from, ValidTo: &to}
	if c.AppliesAt(from.Add(-time.Second)) || !c.AppliesAt(from) || c.AppliesAt(to) {
		t.Fatal("validity is [from, to)")
	}
	if !(Characteristic{}).AppliesAt(from) {
		t.Fatal("unbounded applies always")
	}
}

func TestConformanceEvaluationID_ReplayAndSupersession(t *testing.T) {
	e := ConformanceEvaluation{Namespace: "default", ObservationRef: "r1", Verdict: VerdictInSpec,
		Characteristic: CharacteristicRef{ID: "chr_a", Version: 1}, Inputs: map[string]string{"property:revision": "C"}}
	if ConformanceEvaluationID(e) != ConformanceEvaluationID(e) {
		t.Fatal("not deterministic")
	}
	b := e
	b.Characteristic = CharacteristicRef{ID: "chr_b", Version: 1}
	b.Supersedes = ConformanceEvaluationID(e)
	back := e
	back.Supersedes = ConformanceEvaluationID(b)
	ids := map[string]bool{ConformanceEvaluationID(e): true, ConformanceEvaluationID(b): true, ConformanceEvaluationID(back): true}
	if len(ids) != 3 {
		t.Fatal("A -> B -> A must be three evaluations")
	}
	if !e.SameJudgement(back) || e.SameJudgement(b) {
		t.Fatal("SameJudgement ignores Supersedes only")
	}
	amb := ConformanceEvaluation{Verdict: VerdictAmbiguous, Candidates: []CharacteristicRef{{Label: "WO-9 v1"}, {Label: "WO-9b v1"}}}
	if got := amb.Label(); got != "ambiguous (WO-9 v1, WO-9b v1)" {
		t.Fatalf("ambiguous label %q", got)
	}
}
