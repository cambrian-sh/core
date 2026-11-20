package objects

import (
	"math/big"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cambrian-sh/core/domain"
)

// numericDecimal renders a scanned NUMERIC (a decimal property's column, or a
// sum/avg/min/max over one) as canonical decimal text, exactly: unscaled
// integer and exponent, never through a float (ADR-0161 D2). false for NULL,
// NaN or infinities, which a decimal column never holds.
func numericDecimal(n pgtype.Numeric) (string, bool) {
	if !n.Valid || n.NaN || n.InfinityModifier != pgtype.Finite || n.Int == nil {
		return "", false
	}
	r := new(big.Rat).SetInt(n.Int)
	scale := 0
	if n.Exp < 0 {
		scale = int(-n.Exp)
		r.Quo(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)))
	} else if n.Exp > 0 {
		r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.Exp)), nil)))
	}
	return domain.RatDecimal(r, scale)
}
