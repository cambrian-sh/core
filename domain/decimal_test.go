package domain

import (
	"errors"
	"math/big"
	"math/rand/v2"
	"testing"
)

func TestParseDecimal(t *testing.T) {
	for in, want := range map[string]string{
		"15.50": "15.50", "+15.50": "15.50", "007": "7", "-0.10": "-0.10", "-0": "0", "-0.00": "0.00",
		"0.1": "0.1", "1000": "1000",
	} {
		if got, err := ParseDecimal(in); err != nil || got != want {
			t.Errorf("ParseDecimal(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-", ".5", "5.", "1e3", "1/3", "1,000", " 1", "NaN", "Inf", "0x10", "1.2.3"} {
		if _, err := ParseDecimal(bad); !errors.Is(err, ErrInvalidDecimal) {
			t.Errorf("ParseDecimal(%q) = %v, want ErrInvalidDecimal", bad, err)
		}
	}
}

func TestDecimalsEqualAndSum(t *testing.T) {
	if !DecimalsEqual("10.0", "10.00") || DecimalsEqual("10.0", "10.01") || DecimalsEqual("x", "x") {
		t.Error("DecimalsEqual compares values")
	}
	if s, err := SumDecimals([]string{"0.1", "0.2"}); err != nil || s != "0.3" {
		t.Errorf("0.1 + 0.2 = %q, %v; want exactly 0.3", s, err)
	}
	if s, _ := SumDecimals([]string{"10.00", "5.5"}); s != "15.50" {
		t.Errorf("sum keeps the largest scale: %q", s)
	}
	if _, err := SumDecimals([]string{"1", "bad"}); err == nil {
		t.Error("a malformed addend summed")
	}
	// Random money: the decimal sum is the exact rational sum.
	r := rand.New(rand.NewPCG(5, 23))
	for i := 0; i < 500; i++ {
		var xs []string
		exact := new(big.Rat)
		for j := 0; j < 1+r.IntN(40); j++ {
			cents := r.Int64N(2_000_000_00) - 1_000_000_00
			x := new(big.Rat).SetFrac64(cents, 10000)
			exact.Add(exact, x)
			xs = append(xs, x.FloatString(4))
		}
		got, err := SumDecimals(xs)
		if err != nil {
			t.Fatal(err)
		}
		g, _ := new(big.Rat).SetString(got)
		if g.Cmp(exact) != 0 {
			t.Fatalf("sum of %v = %s, exact %s", xs, got, exact.FloatString(4))
		}
	}
}

func TestRatDecimal(t *testing.T) {
	if s, ok := RatDecimal(big.NewRat(1000, 1), 3); !ok || s != "1000.000" {
		t.Errorf("RatDecimal(1000, 3) = %q %v", s, ok)
	}
	if s, ok := RatDecimal(big.NewRat(1, 8), 0); !ok || s != "0.125" {
		t.Errorf("RatDecimal(1/8) = %q %v", s, ok)
	}
	if _, ok := RatDecimal(big.NewRat(1, 3), 0); ok {
		t.Error("1/3 has no exact decimal")
	}
}

func TestKindRegistry_DecimalValues(t *testing.T) {
	min, max := 0.0, 100.0
	reg, err := NewKindRegistry([]KindSpec{{Kind: "inv", Predicates: map[string]ValueSpec{
		"amount": {Type: ValueTypeDecimal, Min: &min, Max: &max, Aggregation: &Aggregation{Class: AggregationAdditive},
			Quantity: &Quantity{Kind: "currency"}},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for v, ok := range map[string]bool{"15.50": true, "100.00": true, "100.01": false, "-0.01": false, "1e2": false} {
		err := reg.ValidateValues("inv", []StatementValue{{Predicate: "amount", Type: ValueTypeDecimal, Decimal: v}})
		if ok != (err == nil) {
			t.Errorf("amount %s: %v", v, err)
		}
	}
	if err := reg.ValidateValues("inv", []StatementValue{{Predicate: "amount", Type: "number", Number: 1}}); err == nil {
		t.Error("a float for a decimal property passed")
	}
	if (ValueSpec{Type: ValueTypeDecimal}).EffectiveAggregation().Class != AggregationNonAdditive {
		t.Error("an undeclared decimal aggregation must read non_additive")
	}
}
