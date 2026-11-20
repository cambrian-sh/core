package domain

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// The decimal value type (ADR-0161 D2 [F11]): an exact number for currency
// and other quantities a float64 cannot hold exactly (0.1 + 0.2 != 0.3). A
// decimal travels as its canonical decimal TEXT (StatementValue.Decimal),
// is stored in a Postgres NUMERIC column, and is summed exactly. Currencies are
// never converted by the platform: a decimal is a number, its currency (if
// any) another property, and FX is dated data used by declared methods.

// ValueTypeDecimal is the declared and statement value type of a decimal.
const ValueTypeDecimal = "decimal"

// MaxDecimalDigits bounds a decimal's significant digits (integer + fraction):
// generous for money and measurements, small enough that no input can make a
// NUMERIC column or a big.Rat sum expensive.
const MaxDecimalDigits = 60

// ErrInvalidDecimal: the text is not a plain decimal number.
var ErrInvalidDecimal = errors.New("not a decimal number")

// ParseDecimal validates s as a plain decimal number — an optional sign,
// digits, an optional fraction ("-12.50", "0.1", "1000") — and returns its
// canonical text: no "+" sign, no leading zeros in the integer part, "-0"
// written "0", the fraction kept exactly as given (its scale is meaningful:
// "15.50" is a two-decimal amount). Exponents, fractions like "1/3", spaces,
// grouping separators, NaN and infinities are refused: an exact value is
// spelled exactly or not at all.
func ParseDecimal(s string) (string, error) {
	t := s
	neg := false
	switch {
	case strings.HasPrefix(t, "-"):
		neg, t = true, t[1:]
	case strings.HasPrefix(t, "+"):
		t = t[1:]
	}
	intPart, frac, hasPoint := strings.Cut(t, ".")
	if intPart == "" || (hasPoint && frac == "") || !allDigits(intPart) || !allDigits(frac) {
		return "", fmt.Errorf("%q: %w", s, ErrInvalidDecimal)
	}
	intPart = strings.TrimLeft(intPart, "0")
	if intPart == "" {
		intPart = "0"
	}
	if len(intPart)+len(frac) > MaxDecimalDigits {
		return "", fmt.Errorf("%q: more than %d digits: %w", s, MaxDecimalDigits, ErrInvalidDecimal)
	}
	out := intPart
	if hasPoint {
		out += "." + frac
	}
	if neg && strings.Trim(out, "0.") != "" {
		out = "-" + out
	}
	return out, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DecimalRat is the exact rational value of a decimal text; false when the
// text is not a decimal.
func DecimalRat(s string) (*big.Rat, bool) {
	c, err := ParseDecimal(s)
	if err != nil {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(c)
	return r, ok
}

// DecimalScale is the number of fraction digits of a canonical decimal text.
func DecimalScale(s string) int {
	if _, frac, ok := strings.Cut(s, "."); ok {
		return len(frac)
	}
	return 0
}

// DecimalsEqual reports whether two decimal texts are the same number
// ("10.0" and "10.00" are). Malformed text equals nothing.
func DecimalsEqual(a, b string) bool {
	ra, ok := DecimalRat(a)
	if !ok {
		return false
	}
	rb, ok := DecimalRat(b)
	return ok && ra.Cmp(rb) == 0
}

// SumDecimals adds decimal texts exactly. The result's scale is the largest
// scale among the inputs (10.00 + 5.5 = 15.50), as Postgres NUMERIC sums do.
// An empty list sums to "0".
func SumDecimals(xs []string) (string, error) {
	sum := new(big.Rat)
	scale := 0
	for _, x := range xs {
		r, ok := DecimalRat(x)
		if !ok {
			return "", fmt.Errorf("sum: %q: %w", x, ErrInvalidDecimal)
		}
		sum.Add(sum, r)
		c, _ := ParseDecimal(x)
		if s := DecimalScale(c); s > scale {
			scale = s
		}
	}
	return sum.FloatString(scale), nil
}

// RatDecimal renders an exact rational as decimal text with at least minScale
// fraction digits, and as many more as its exact decimal expansion needs; false
// when the expansion does not terminate within MaxDecimalDigits fraction
// digits (1/3 has no exact decimal).
func RatDecimal(r *big.Rat, minScale int) (string, bool) {
	for scale := minScale; scale <= MaxDecimalDigits; scale++ {
		s := r.FloatString(scale)
		back, ok := new(big.Rat).SetString(s)
		if ok && back.Cmp(r) == 0 {
			c, err := ParseDecimal(s)
			return c, err == nil
		}
	}
	return "", false
}
