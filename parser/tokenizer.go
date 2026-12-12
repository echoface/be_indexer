package parser

import (
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/internal/util"
)

var (
	tokenizerMu      sync.RWMutex
	tokenizerFactory = map[string]func() ValueTokenizer{}
)

func init() {
	RegisterValueTokenizer("default", func() ValueTokenizer { return NewDefaultTokenizer() })
	RegisterValueTokenizer("number", func() ValueTokenizer { return NewNumberTokenizer() })
}

func RegisterValueTokenizer(name string, factory func() ValueTokenizer) {
	tokenizerMu.Lock()
	defer tokenizerMu.Unlock()
	tokenizerFactory[name] = factory
}

func HasValueTokenizer(name string) bool {
	tokenizerMu.RLock()
	defer tokenizerMu.RUnlock()
	_, ok := tokenizerFactory[name]
	return ok
}

func NewValueTokenizer(name string) (ValueTokenizer, bool) {
	tokenizerMu.RLock()
	factory, ok := tokenizerFactory[name]
	tokenizerMu.RUnlock()
	if !ok || factory == nil {
		return nil, false
	}
	return factory(), true
}

// defaultTokenizer converts typed values to string terms identically for build and query.
type defaultTokenizer struct{}

func (d *defaultTokenizer) TokenizeValue(v interface{}) ([]string, error) {
	return ValuesToStrings(v)
}

func (d *defaultTokenizer) TokenizeAssign(v interface{}) ([]string, error) {
	return ValuesToStrings(v)
}

func (d *defaultTokenizer) appendAssignKeys(v interface{}, dst []EncodedQuery) ([]EncodedQuery, error) {
	switch val := v.(type) {
	case nil:
		return dst, nil
	case string:
		return append(dst, core.StringQueryKey(val)), nil
	case []string:
		for _, s := range util.DistinctString(val) {
			dst = append(dst, core.StringQueryKey(s))
		}
		return dst, nil
	case int:
		return append(dst, core.StringQueryKey(strconv.Itoa(val))), nil
	case int64:
		return append(dst, core.StringQueryKey(strconv.FormatInt(val, 10))), nil
	}
	terms, err := ValuesToStrings(v)
	if err != nil {
		return dst, err
	}
	for _, s := range util.DistinctString(terms) {
		dst = append(dst, core.StringQueryKey(s))
	}
	return dst, nil
}

// NewDefaultTokenizer creates the default ValueTokenizer.
func NewDefaultTokenizer() ValueTokenizer {
	return &defaultTokenizer{}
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
