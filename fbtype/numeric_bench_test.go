package fbtype

import (
	"math/big"
	"testing"
)

var numericBenchmarkCases = []struct {
	name string
	Int  *big.Int
	exp  int32
}{
	{name: "NilInt"},
	{name: "Zero", Int: big.NewInt(0)},
	{name: "PositiveInteger", Int: big.NewInt(12345)},
	{name: "NegativeInteger", Int: big.NewInt(-12345)},
	{name: "PositiveExponent", Int: big.NewInt(12345), exp: 3},
	{name: "LargePositiveExponent", Int: big.NewInt(12345), exp: 34},
	{name: "NegativeWithLargePositiveExponent", Int: big.NewInt(-1), exp: 37},
	{name: "NegativeExponent", Int: big.NewInt(12345), exp: -2},
	{name: "ScaledZero", Int: big.NewInt(0), exp: -2},
	{name: "NegativeAmount", Int: big.NewInt(-1999), exp: -2},
	{name: "FractionWithoutLeadingZeros", Int: big.NewInt(-1234), exp: -4},
	{name: "FractionBelowOne", Int: big.NewInt(75), exp: -3},
	{name: "ManyLeadingZeros", Int: big.NewInt(-1234), exp: -38},
	{name: "FractionWithTrailingZeros", Int: big.NewInt(123400), exp: -4},
	{name: "ScaledInt128", Int: new(big.Int).Set(int128Min), exp: -38},
	{name: "LargeScaleWithTrailingZeros", Int: big.NewInt(-100000000), exp: -46},
}

func BenchmarkNumberTextBytes(b *testing.B) {
	for _, tc := range numericBenchmarkCases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()

			n := Numeric{Int: tc.Int, Exp: tc.exp, Valid: true}
			for b.Loop() {
				n.numberTextBytes()
			}
		})
	}
}

func BenchmarkEncodeNumericText(b *testing.B) {
	for _, tc := range numericBenchmarkCases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()

			n := Numeric{Int: tc.Int, Exp: tc.exp, Valid: true}
			for b.Loop() {
				_, err := encodeNumericText(n)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkEncodeNumericString(b *testing.B) {
	for _, tc := range numericBenchmarkCases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()

			n := Numeric{Int: tc.Int, Exp: tc.exp, Valid: true}
			for b.Loop() {
				_ = n.String()
			}
		})
	}
}
