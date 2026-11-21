package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAggregation_JSONBothForms(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Aggregation
	}{
		{`"additive"`, Aggregation{Class: AggregationAdditive}},
		{`"non_additive"`, Aggregation{Class: AggregationNonAdditive}},
		{`{"semi_additive":["warehouse","product"]}`, Aggregation{Class: AggregationSemiAdditive, Dimensions: []string{"warehouse", "product"}}},
	} {
		var a Aggregation
		if err := json.Unmarshal([]byte(tc.in), &a); err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if a.Class != tc.want.Class || strings.Join(a.Dimensions, ",") != strings.Join(tc.want.Dimensions, ",") {
			t.Errorf("%s = %+v, want %+v", tc.in, a, tc.want)
		}
		out, err := json.Marshal(a)
		if err != nil || string(out) != tc.in {
			t.Errorf("round trip of %s = %s, %v", tc.in, out, err)
		}
	}
	for _, bad := range []string{`{"additive":[]}`, `{"semi_additive":["a"],"x":[]}`, `7`} {
		var a Aggregation
		if err := json.Unmarshal([]byte(bad), &a); err == nil {
			t.Errorf("%s decoded as %+v, want a refusal", bad, a)
		}
	}
	// A spec without dimensions marshals exactly as before ADR-0161 (object
	// table fingerprints stay put).
	raw, _ := json.Marshal(ValueSpec{Type: "number"})
	if string(raw) != `{"type":"number"}` {
		t.Errorf("a plain spec marshals as %s", raw)
	}
}

func TestNewKindRegistry_ValidatesDimensions(t *testing.T) {
	spec := func(preds map[string]ValueSpec) []KindSpec { return []KindSpec{{Kind: "k", Predicates: preds}} }
	ok := map[string]ValueSpec{
		"level": {Type: "number", Temporal: TemporalBalance, Aggregation: &Aggregation{Class: AggregationSemiAdditive, Dimensions: []string{"site"}},
			Quantity: &Quantity{Kind: "volume", Unit: "l", Reference: map[string]string{"temperature": "15C"}}, Freshness: "24h"},
		"temp":   {Type: "number", Temporal: TemporalSeries},
		"margin": {Type: "number", Origin: &PropertyOrigin{Derived: &DerivedOrigin{Function: "margin@1", Inputs: []string{"level"}}}},
		"site":   {Type: "text"},
	}
	if _, err := NewKindRegistry(spec(ok), nil); err != nil {
		t.Fatalf("valid dimensions refused: %v", err)
	}
	for name, tc := range map[string]struct {
		v    ValueSpec
		want string
	}{
		"unknown temporal":      {ValueSpec{Type: "number", Temporal: "weekly"}, "unknown temporal"},
		"balance on text":       {ValueSpec{Type: "text", Temporal: TemporalBalance}, "needs a number"},
		"function without @":    {ValueSpec{Type: "number", Origin: &PropertyOrigin{Derived: &DerivedOrigin{Function: "margin"}}}, "<name>@<version>"},
		"own input":             {ValueSpec{Type: "number", Origin: &PropertyOrigin{Derived: &DerivedOrigin{Function: "f@1", Inputs: []string{"x"}}}}, "its own input"},
		"aggregation on text":   {ValueSpec{Type: "text", Aggregation: &Aggregation{Class: AggregationAdditive}}, "only valid on a number"},
		"unknown aggregation":   {ValueSpec{Type: "number", Aggregation: &Aggregation{Class: "mostly"}}, "unknown aggregation"},
		"semi without dims":     {ValueSpec{Type: "number", Aggregation: &Aggregation{Class: AggregationSemiAdditive}}, "names the dimensions"},
		"semi undeclared dim":   {ValueSpec{Type: "number", Aggregation: &Aggregation{Class: AggregationSemiAdditive, Dimensions: []string{"nope"}}}, "not a declared property"},
		"semi dim twice":        {ValueSpec{Type: "number", Aggregation: &Aggregation{Class: AggregationSemiAdditive, Dimensions: []string{"site", "site"}}}, "twice"},
		"additive with dims":    {ValueSpec{Type: "number", Aggregation: &Aggregation{Class: AggregationAdditive, Dimensions: []string{"site"}}}, "takes no dimensions"},
		"quantity on text":      {ValueSpec{Type: "text", Quantity: &Quantity{Kind: "length"}}, "only valid on a number"},
		"quantity without kind": {ValueSpec{Type: "number", Quantity: &Quantity{Unit: "mm"}}, "names its kind"},
		"bad freshness":         {ValueSpec{Type: "number", Freshness: "soon"}, "positive duration"},
		"negative freshness":    {ValueSpec{Type: "number", Freshness: "-1h"}, "positive duration"},
	} {
		_, err := NewKindRegistry(spec(map[string]ValueSpec{"x": tc.v, "site": {Type: "text"}}), nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.want)
		}
	}
}

func TestEffectiveDimensions(t *testing.T) {
	if (ValueSpec{Type: "number"}).EffectiveAggregation().Class != AggregationAdditive {
		t.Error("a number declared without an aggregation must read additive (D11)")
	}
	if (ValueSpec{Type: "text"}).EffectiveAggregation().Class != AggregationNonAdditive {
		t.Error("a text property is never additive")
	}
	if (ValueSpec{Type: "text"}).EffectiveTemporal() != TemporalState {
		t.Error("temporal defaults to state")
	}
	if DerivedSource("margin@1") != "derived:margin@1" {
		t.Error("derived source form")
	}
}

func TestStampNewNumberAggregation(t *testing.T) {
	prev := OntologyDoc{Kinds: []KindSpec{{Kind: "order", Predicates: map[string]ValueSpec{
		"total":  {Type: "number"}, // declared before ADR-0161: stays unset (= additive)
		"weight": {Type: "number", Aggregation: &Aggregation{Class: AggregationAdditive}},
	}}}}
	next := OntologyDoc{Kinds: []KindSpec{
		{Kind: "order", Predicates: map[string]ValueSpec{
			"total":    {Type: "number"},
			"weight":   {Type: "number"},
			"discount": {Type: "number"},
			"note":     {Type: "text"},
			"rate":     {Type: "number", Aggregation: &Aggregation{Class: AggregationAdditive}},
		}},
		{Kind: "pallet", Predicates: map[string]ValueSpec{"count": {Type: "number"}}},
	}}
	got := StampNewNumberAggregation(prev, next)
	order, pallet := got.Kinds[0].Predicates, got.Kinds[1].Predicates
	if order["total"].Aggregation != nil {
		t.Errorf("legacy total got %+v, want unset (additive)", order["total"].Aggregation)
	}
	if a := order["weight"].Aggregation; a == nil || a.Class != AggregationAdditive {
		t.Errorf("restated weight = %+v, want prev's additive", a)
	}
	for name, v := range map[string]ValueSpec{"order.discount": order["discount"], "pallet.count": pallet["count"]} {
		if v.Aggregation == nil || v.Aggregation.Class != AggregationNonAdditive {
			t.Errorf("new number %s = %+v, want non_additive", name, v.Aggregation)
		}
	}
	if order["note"].Aggregation != nil || order["rate"].Aggregation.Class != AggregationAdditive {
		t.Error("a text property or an explicit aggregation must be left alone")
	}
	if next.Kinds[0].Predicates["discount"].Aggregation != nil {
		t.Error("StampNewNumberAggregation modified its input")
	}
}

// ADR-0164 D1: a property may declare its measurement uncertainty (standard,
// expanded with k, tolerance); the registry refuses one it cannot read, and the
// JSON form round-trips.
func TestNewKindRegistry_ValidatesMeasurementUncertainty(t *testing.T) {
	spec := func(v ValueSpec) []KindSpec {
		return []KindSpec{{Kind: "k", Predicates: map[string]ValueSpec{"x": v}}}
	}
	for name, u := range map[string]PropertyUncertainty{
		"standard":  {Kind: PropertyUncertaintyStandard, Value: 0.002},
		"expanded":  {Kind: PropertyUncertaintyExpanded, Value: 0.004, K: 2},
		"tolerance": {Kind: PropertyUncertaintyTolerance, Value: 0.01},
	} {
		u := u
		if _, err := NewKindRegistry(spec(ValueSpec{Type: "number", MeasurementUncertainty: &u}), nil); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, tc := range map[string]struct {
		v    ValueSpec
		want string
	}{
		"on text":            {ValueSpec{Type: "text", MeasurementUncertainty: &PropertyUncertainty{Kind: "standard", Value: 1}}, "only valid on a number"},
		"unknown kind":       {ValueSpec{Type: "number", MeasurementUncertainty: &PropertyUncertainty{Kind: "vibes", Value: 1}}, "unknown measurement uncertainty kind"},
		"expanded without k": {ValueSpec{Type: "number", MeasurementUncertainty: &PropertyUncertainty{Kind: "expanded", Value: 1}}, "coverage factor k > 0"},
		"k on standard":      {ValueSpec{Type: "number", MeasurementUncertainty: &PropertyUncertainty{Kind: "standard", Value: 1, K: 2}}, "only valid on an expanded"},
		"zero value":         {ValueSpec{Type: "number", MeasurementUncertainty: &PropertyUncertainty{Kind: "tolerance"}}, "positive finite"},
		"negative value":     {ValueSpec{Type: "decimal", MeasurementUncertainty: &PropertyUncertainty{Kind: "standard", Value: -1}}, "positive finite"},
	} {
		_, err := NewKindRegistry(spec(tc.v), nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.want)
		}
	}
	in := `{"type":"number","measurement_uncertainty":{"kind":"expanded","value":0.004,"k":2}}`
	var v ValueSpec
	if err := json.Unmarshal([]byte(in), &v); err != nil {
		t.Fatal(err)
	}
	if u := v.MeasurementUncertainty; u == nil || u.Kind != "expanded" || u.Value != 0.004 || u.K != 2 {
		t.Fatalf("decoded %+v", v.MeasurementUncertainty)
	}
	if out, _ := json.Marshal(v); string(out) != in {
		t.Errorf("round trip = %s", out)
	}
}

// Declaring or changing a measurement uncertainty re-interprets no stored
// value, so the change is additive even on a populated property.
func TestClassify_MeasurementUncertaintyIsAdditive(t *testing.T) {
	old := OntologyDoc{Kinds: []KindSpec{{Kind: "part", Predicates: map[string]ValueSpec{"d": {Type: "number"}}}}}
	nw := OntologyDoc{Kinds: []KindSpec{{Kind: "part", Predicates: map[string]ValueSpec{"d": {Type: "number",
		MeasurementUncertainty: &PropertyUncertainty{Kind: PropertyUncertaintyExpanded, Value: 0.004, K: 2}}}}}}
	changes := ClassifyOntologyChangeWith(old, nw, func(string, string) bool { return true })
	if len(changes) != 1 || changes[0].Class != ChangeAdditive || !strings.Contains(changes[0].Detail, "measurement uncertainty none -> expanded(k=2) 0.004") {
		t.Fatalf("changes = %+v", changes)
	}
}
