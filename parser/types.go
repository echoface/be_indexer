package parser

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/echoface/be_indexer/util"
)

type (
	// ValueTokenizer converts values to string lists for index term construction.
	// Supports bidirectional parsing: indexing phase and query phase may differ.
	ValueTokenizer interface {
		// TokenizeValue parses a boolean expression value for indexing.
		TokenizeValue(v interface{}) ([]string, error)

		// TokenizeAssign parses query assignment values.
		TokenizeAssign(v interface{}) ([]string, error)
	}
)

// floatToExactInt64 converts a finite float64 with no fractional part into int64.
// Non-integer floats (e.g. 18.9), NaN, Inf, and out-of-range values are rejected
// instead of silently truncating. Exact integer floats (e.g. JSON-decoded 20.0)
// are accepted.
func floatToExactInt64(f float64) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("non-finite float %v cannot be converted to int64", f)
	}
	if math.Trunc(f) != f {
		return 0, fmt.Errorf("fractional float %v cannot be converted to int64 without precision loss", f)
	}
	// int64 range is [-2^63, 2^63 - 1]. float64 represents -2^63 exactly,
	// while +2^63 (9223372036854775808.0) overflows int64.
	if f < -9223372036854775808.0 || f >= 9223372036854775808.0 {
		return 0, fmt.Errorf("float %v overflows int64", f)
	}
	return int64(f), nil
}

// ParseIntegerNumber converts a single numeric value (or decimal string) to int64.
// When exactFloat is true, exact integer floats (e.g. 20.0 from JSON) are accepted
// while fractional floats (e.g. 18.9) and uint64 > MaxInt64 are rejected.
func ParseIntegerNumber(v interface{}, exactFloat bool) (int64, error) {
	switch n := v.(type) {
	case int:
		return int64(n), nil
	case int8:
		return int64(n), nil
	case int16:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case int64:
		return n, nil
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, fmt.Errorf("uint value %d overflows int64", n)
		}
		return int64(n), nil
	case uint8:
		return int64(n), nil
	case uint16:
		return int64(n), nil
	case uint32:
		return int64(n), nil
	case uint64:
		if n > math.MaxInt64 {
			return 0, fmt.Errorf("uint64 value %d overflows int64", n)
		}
		return int64(n), nil
	case float32:
		if !exactFloat {
			return 0, fmt.Errorf("float not supported: %v", v)
		}
		return floatToExactInt64(float64(n))
	case float64:
		if !exactFloat {
			return 0, fmt.Errorf("float not supported: %v", v)
		}
		return floatToExactInt64(n)
	case json.Number:
		return parseStringInt64(string(n), exactFloat)
	case string:
		return parseStringInt64(n, exactFloat)
	default:
		return 0, fmt.Errorf("not supported number type:%T", v)
	}
}

func parseStringInt64(s string, exactFloat bool) (int64, error) {
	if num, err := strconv.ParseInt(s, 10, 64); err == nil {
		return num, nil
	}
	if exactFloat {
		if fv, err := strconv.ParseFloat(s, 64); err == nil {
			return floatToExactInt64(fv)
		}
	}
	return 0, fmt.Errorf("invalid integer number: %q", s)
}

// ParseIntegers converts a scalar or typed slice into []int64 without reflection.
func ParseIntegers(v interface{}, exactFloat bool) ([]int64, error) {
	if util.NilInterface(v) {
		return nil, nil
	}
	switch t := v.(type) {
	case int:
		return []int64{int64(t)}, nil
	case int8:
		return []int64{int64(t)}, nil
	case int16:
		return []int64{int64(t)}, nil
	case int32:
		return []int64{int64(t)}, nil
	case int64:
		return []int64{t}, nil
	case uint, uint8, uint16, uint32, uint64, float32, float64, json.Number, string:
		num, err := ParseIntegerNumber(t, exactFloat)
		if err != nil {
			return nil, err
		}
		return []int64{num}, nil
	case []int64:
		return t, nil
	case []int:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []int32:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []int16:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []int8:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []uint:
		res := make([]int64, len(t))
		for i, x := range t {
			if uint64(x) > math.MaxInt64 {
				return nil, fmt.Errorf("uint value %d overflows int64", x)
			}
			res[i] = int64(x)
		}
		return res, nil
	case []uint64:
		res := make([]int64, len(t))
		for i, x := range t {
			if x > math.MaxInt64 {
				return nil, fmt.Errorf("uint64 value %d overflows int64", x)
			}
			res[i] = int64(x)
		}
		return res, nil
	case []uint32:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []uint16:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []uint8:
		res := make([]int64, len(t))
		for i, x := range t {
			res[i] = int64(x)
		}
		return res, nil
	case []float64:
		res := make([]int64, len(t))
		for i, x := range t {
			num, err := ParseIntegerNumber(x, exactFloat)
			if err != nil {
				return nil, err
			}
			res[i] = num
		}
		return res, nil
	case []float32:
		res := make([]int64, len(t))
		for i, x := range t {
			num, err := ParseIntegerNumber(x, exactFloat)
			if err != nil {
				return nil, err
			}
			res[i] = num
		}
		return res, nil
	case []json.Number:
		res := make([]int64, len(t))
		for i, x := range t {
			num, err := parseStringInt64(string(x), exactFloat)
			if err != nil {
				return nil, err
			}
			res[i] = num
		}
		return res, nil
	case []string:
		res := make([]int64, len(t))
		for i, x := range t {
			num, err := parseStringInt64(x, exactFloat)
			if err != nil {
				return nil, err
			}
			res[i] = num
		}
		return res, nil
	case []interface{}:
		res := make([]int64, len(t))
		for i, iv := range t {
			num, err := ParseIntegerNumber(iv, exactFloat)
			if err != nil {
				return nil, fmt.Errorf("value %v: %w", iv, err)
			}
			res[i] = num
		}
		return res, nil
	default:
		return nil, fmt.Errorf("value type [%T] not support", v)
	}
}
