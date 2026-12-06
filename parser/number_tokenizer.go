package parser

import (
	"strconv"

	"github.com/echoface/be_indexer/core"
)

// NumberTokenizer converts exact numeric scalars or lists to decimal integer terms.
// Exact integer floats (e.g. JSON-decoded 20.0) are accepted; fractional floats
// (e.g. 18.9) and uint64 > MaxInt64 are rejected instead of silently truncating.
type NumberTokenizer struct{}

// NewNumberTokenizer creates a NumberTokenizer.
func NewNumberTokenizer() *NumberTokenizer {
	return &NumberTokenizer{}
}

// TokenizeAssign implements ValueTokenizer for query phase.
func (p *NumberTokenizer) TokenizeAssign(v interface{}) ([]string, error) {
	return p.tokenize(v)
}

// TokenizeValue implements ValueTokenizer for indexing phase.
func (p *NumberTokenizer) TokenizeValue(v interface{}) ([]string, error) {
	return p.tokenize(v)
}

// appendAssignKeys avoids intermediate []int64 and []string allocations for
// single-value integer assignments on the retrieval hot path.
func (p *NumberTokenizer) appendAssignKeys(v interface{}, dst []EncodedQuery) ([]EncodedQuery, error) {
	switch n := v.(type) {
	case nil:
		return dst, nil
	case int:
		return append(dst, core.StringQueryKey(strconv.Itoa(n))), nil
	case int64:
		return append(dst, core.StringQueryKey(strconv.FormatInt(n, 10))), nil
	case int32:
		return append(dst, core.StringQueryKey(strconv.FormatInt(int64(n), 10))), nil
	}
	ids, err := ParseIntegers(v, true)
	if err != nil {
		return dst, err
	}
	ids = distinctInt64(ids)
	for _, id := range ids {
		dst = append(dst, core.StringQueryKey(strconv.FormatInt(id, 10)))
	}
	return dst, nil
}

func (p *NumberTokenizer) tokenize(v interface{}) ([]string, error) {
	ids, err := ParseIntegers(v, true)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	results := make([]string, len(ids))
	for i, id := range ids {
		results[i] = strconv.FormatInt(id, 10)
	}
	return results, nil
}
