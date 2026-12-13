package parser_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/echoface/be_indexer/v2/parser"
)

func TestParseIntegerNumber_ExactPrecision(t *testing.T) {
	valid := []struct {
		name  string
		input any
		exact bool
		want  int64
	}{
		{"int64_max", int64(math.MaxInt64), true, math.MaxInt64},
		{"int64_min", int64(math.MinInt64), true, math.MinInt64},
		{"snowflake_string", "9007199254740993", false, 9007199254740993},
		{"snowflake_string_dot0", "9007199254740993.0", true, 9007199254740993},
		{"max_int64_dot000", "9223372036854775807.000", true, math.MaxInt64},
		{"min_int64_dot0", "-9223372036854775808.0", true, math.MinInt64},
		{"neg_zero_dot0", "-0.0", true, 0},
		{"pos_zero_dot0", "+0.0", true, 0},
		{"float64_max_safe", float64((1 << 53) - 1), true, (1 << 53) - 1},
		{"float64_min_safe", -float64((1 << 53) - 1), true, -((1 << 53) - 1)},
		{"float32_max_safe", float32((1 << 24) - 1), true, (1 << 24) - 1},
		{"float32_min_safe", -float32((1 << 24) - 1), true, -((1 << 24) - 1)},
		{"json_number_snowflake", json.Number("9007199254740993"), false, 9007199254740993},
		{"json_number_snowflake_dot0", json.Number("9007199254740993.0"), true, 9007199254740993},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := parser.ParseIntegerNumber(tc.input, tc.exact)
			if err != nil {
				t.Fatalf("ParseIntegerNumber(%#v, %v) failed: %v", tc.input, tc.exact, err)
			}
			if got != tc.want {
				t.Fatalf("ParseIntegerNumber(%#v, %v) = %d, want %d", tc.input, tc.exact, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name  string
		input any
		exact bool
	}{
		{"float64_2pow53", float64(1 << 53), true},
		{"float64_2pow53_plus1_rounded", float64(int64((1 << 53) + 1)), true},
		{"float64_neg_2pow53", -float64(1 << 53), true},
		{"float32_2pow24", float32(1 << 24), true},
		{"float32_neg_2pow24", -float32(1 << 24), true},
		{"float64_frac", 18.5, true},
		{"float32_frac", float32(18.5), true},
		{"float64_nan", math.NaN(), true},
		{"float64_pos_inf", math.Inf(1), true},
		{"float64_neg_inf", math.Inf(-1), true},
		{"str_frac_large", "9007199254740992.5", true},
		{"str_tiny_frac", "18.00000000000000001", true},
		{"str_overflow_dot0", "9223372036854775808.0", true},
		{"str_sci_notation", "1e3", true},
		{"str_sci_large", "1e18", true},
		{"str_hex", "0x10", true},
		{"str_hex_float", "0x1p4", true},
		{"str_underscore", "9_007_199_254_740_993", true},
		{"str_leading_dot", ".0", true},
		{"str_trailing_dot", "18.", true},
		{"str_sign_dot0", "-.0", true},
		{"str_dot0_exact_false", "18.0", false},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if got, err := parser.ParseIntegerNumber(tc.input, tc.exact); err == nil {
				t.Fatalf("ParseIntegerNumber(%#v, %v) unexpectedly succeeded with %d", tc.input, tc.exact, got)
			}
		})
	}
}
