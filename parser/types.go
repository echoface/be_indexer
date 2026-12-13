package parser

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/echoface/be_indexer/v2/internal/util"
)

const (
	// maxSafeFloat64Int is the largest bound within which every integer is
	// uniquely representable in IEEE-754 float64 (2^53 - 1). Note that 2^53 is
	// representable, so values like 2^53+1 silently round onto 2^53; hence |f| >= 2^53
	// must be rejected to prevent silent integer corruption.
	maxSafeFloat64Int = float64((1 << 53) - 1)
	// maxSafeFloat32Int is 2^24 - 1 (16777215).
	maxSafeFloat32Int = float32((1 << 24) - 1)
)

// float64ToExactInt64 converts a finite, integer-valued float64 within exact
// 53-bit integer precision into int64. Values exceeding +-maxSafeFloat64Int
// are rejected so 64-bit IDs (e.g. Snowflake) can never silently round.
func float64ToExactInt64(f float64) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("non-finite float %v cannot be converted to int64", f)
	}
	if f < -maxSafeFloat64Int || f > maxSafeFloat64Int {
		return 0, fmt.Errorf("float64 %v exceeds exact 53-bit integer precision; use int64, json.Number, or a decimal string", f)
	}
	if math.Trunc(f) != f {
		return 0, fmt.Errorf("fractional float %v cannot be converted to int64 without precision loss", f)
	}
	return int64(f), nil
}

// float32ToExactInt64 converts a finite, integer-valued float32 within exact
// 24-bit integer precision into int64.
func float32ToExactInt64(f float32) (int64, error) {
	f64 := float64(f)
	if math.IsNaN(f64) || math.IsInf(f64, 0) {
		return 0, fmt.Errorf("non-finite float %v cannot be converted to int64", f)
	}
	if f < -maxSafeFloat32Int || f > maxSafeFloat32Int {
		return 0, fmt.Errorf("float32 %v exceeds exact 24-bit integer precision; use int64, json.Number, or a decimal string", f)
	}
	if math.Trunc(f64) != f64 {
		return 0, fmt.Errorf("fractional float %v cannot be converted to int64 without precision loss", f)
	}
	return int64(f64), nil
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
		return float32ToExactInt64(n)
	case float64:
		if !exactFloat {
			return 0, fmt.Errorf("float not supported: %v", v)
		}
		return float64ToExactInt64(n)
	case json.Number:
		return parseStringInt64(string(n), exactFloat)
	case string:
		return parseStringInt64(n, exactFloat)
	default:
		return 0, fmt.Errorf("not supported number type:%T", v)
	}
}

func parseStringInt64(s string, exactFloat bool) (int64, error) {
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		if num, err := strconv.ParseInt(s, 10, 64); err == nil {
			return num, nil
		}
		return 0, fmt.Errorf("invalid integer number: %q", s)
	}
	if !exactFloat {
		return 0, fmt.Errorf("invalid integer number: %q", s)
	}
	intPart, fracPart := s[:dot], s[dot+1:]
	if len(intPart) == 0 || len(fracPart) == 0 {
		return 0, fmt.Errorf("invalid integer number: %q", s)
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] != '0' {
			return 0, fmt.Errorf("invalid integer number: %q", s)
		}
	}
	if num, err := strconv.ParseInt(intPart, 10, 64); err == nil {
		return num, nil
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

// ValueToString converts a single scalar value to string without reflection.
func ValueToString(v interface{}) (string, error) {
	switch val := v.(type) {
	case string:
		return val, nil
	case json.Number:
		return string(val), nil
	case int:
		return strconv.Itoa(val), nil
	case int8:
		return strconv.FormatInt(int64(val), 10), nil
	case int16:
		return strconv.FormatInt(int64(val), 10), nil
	case int32:
		return strconv.FormatInt(int64(val), 10), nil
	case int64:
		return strconv.FormatInt(val, 10), nil
	case uint:
		return strconv.FormatUint(uint64(val), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(val), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(val), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(val), 10), nil
	case uint64:
		return strconv.FormatUint(val, 10), nil
	case float64:
		return strconv.FormatFloat(val, 'g', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(val), 'g', -1, 32), nil
	default:
		return "", fmt.Errorf("unsupported value type: %T", v)
	}
}

// ValuesToStrings converts a scalar or slice to a string slice without reflection.
func ValuesToStrings(v interface{}) ([]string, error) {
	if v == nil {
		return nil, nil
	}

	switch val := v.(type) {
	case string:
		return []string{val}, nil
	case []string:
		return val, nil
	case json.Number:
		return []string{string(val)}, nil
	case int:
		return []string{strconv.Itoa(val)}, nil
	case int64:
		return []string{strconv.FormatInt(val, 10)}, nil
	case int32:
		return []string{strconv.FormatInt(int64(val), 10)}, nil
	case int8, int16, uint, uint8, uint16, uint32, uint64, float64, float32:
		s, err := ValueToString(val)
		if err != nil {
			return nil, err
		}
		return []string{s}, nil
	case []json.Number:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = string(x)
		}
		return result, nil
	case []int:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.Itoa(x)
		}
		return result, nil
	case []int64:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatInt(x, 10)
		}
		return result, nil
	case []int32:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatInt(int64(x), 10)
		}
		return result, nil
	case []int16:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatInt(int64(x), 10)
		}
		return result, nil
	case []int8:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatInt(int64(x), 10)
		}
		return result, nil
	case []uint:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatUint(uint64(x), 10)
		}
		return result, nil
	case []uint64:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatUint(x, 10)
		}
		return result, nil
	case []uint32:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatUint(uint64(x), 10)
		}
		return result, nil
	case []uint16:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatUint(uint64(x), 10)
		}
		return result, nil
	case []uint8:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatUint(uint64(x), 10)
		}
		return result, nil
	case []float64:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatFloat(x, 'g', -1, 64)
		}
		return result, nil
	case []float32:
		result := make([]string, len(val))
		for i, x := range val {
			result[i] = strconv.FormatFloat(float64(x), 'g', -1, 32)
		}
		return result, nil
	case []interface{}:
		result := make([]string, len(val))
		for i, elem := range val {
			s, err := ValueToString(elem)
			if err != nil {
				return nil, err
			}
			result[i] = s
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported value type: %T", v)
	}
}
