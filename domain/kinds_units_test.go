package domain

import (
	"errors"
	"testing"
)

// ADR-0161 D2: the property a typed row belongs to (PropertySpec) and the
// write-side unit check (CheckObservationUnit).
func TestPropertySpec_ObjectKindThenObservationKind(t *testing.T) {
	reg, err := NewKindRegistry([]KindSpec{
		{Kind: "part", Predicates: map[string]ValueSpec{
			"diameter": {Type: "number", Quantity: &Quantity{Kind: "length", Unit: "mm"}},
		}},
		{Kind: ObservationKind, Predicates: map[string]ValueSpec{
			"temperature": {Type: "number", Quantity: &Quantity{Kind: "thermodynamic_temperature", Unit: "K"}},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := reg.PropertySpec("part/P-1", "diameter"); !ok || v.Quantity.Unit != "mm" {
		t.Errorf("part/P-1 diameter = %+v %v, want the part kind's spec", v, ok)
	}
	if _, ok := reg.PropertySpec("part/P-1", "temperature"); ok {
		t.Error("an object kind's undeclared predicate must not fall through to the observation kind")
	}
	if v, ok := reg.PropertySpec("sensor-7", "temperature"); !ok || v.Quantity.Unit != "K" {
		t.Errorf("an entity of no kind reads the reserved observation kind: %+v %v", v, ok)
	}
	if _, ok := reg.PropertySpec("sensor-7", "humidity"); ok {
		t.Error("an undeclared observation predicate has no spec")
	}
	var nilReg *KindRegistry
	if _, ok := nilReg.PropertySpec("part/P-1", "diameter"); ok {
		t.Error("a nil registry declares nothing")
	}
}

func TestCheckObservationUnit(t *testing.T) {
	mm := ValueSpec{Type: "number", Quantity: &Quantity{Kind: "length", Unit: "mm"}}
	count := ValueSpec{Type: "number", Quantity: &Quantity{Kind: "count"}}
	plain := ValueSpec{Type: "number"}
	for _, tc := range []struct {
		name string
		spec ValueSpec
		unit string
		ok   bool
	}{
		{"declared unit", mm, "mm", true},
		{"no unit stated", mm, "", true},
		{"another unit, not converted", mm, "in", false},
		{"count-like in its source unit", count, "box", true},
		{"no quantity at all", plain, "kg", true},
	} {
		err := CheckObservationUnit(tc.spec, tc.unit)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, ErrKindRefused) {
			t.Errorf("%s: %v, want ErrKindRefused", tc.name, err)
		}
	}
}
