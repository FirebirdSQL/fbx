package fbtype

import (
	"math/big"
	"testing"
)

func BenchmarkNumberTextBytes(b *testing.B) {
	cases := []struct {
		name string
		Int  *big.Int
		exp  int32
	}{
		{name: "Zero", Int: big.NewInt(0)},
		{name: "PositiveInteger", Int: big.NewInt(12345)},
		{name: "NegativeInteger", Int: big.NewInt(-12345)},
		{name: "PositiveExponent", Int: big.NewInt(12345), exp: 3},
		{name: "NegativeExponent", Int: big.NewInt(12345), exp: -2},
		{name: "ScaledZero", Int: big.NewInt(0), exp: -2},
		{name: "NegativeAmount", Int: big.NewInt(-1999), exp: -2},
		{name: "FractionBelowOne", Int: big.NewInt(75), exp: -3},
		{name: "FractionWithTrailingZeros", Int: big.NewInt(123400), exp: -4},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()

			n := Numeric{Int: tc.Int, Exp: tc.exp, Valid: true}
			for b.Loop() {
				n.numberTextBytes()
			}
		})
	}
}
