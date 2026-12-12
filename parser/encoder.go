package parser

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/internal/util"
)

// EncodedRecord is one build-side record produced from a Constraint.
// A constraint can produce several records, e.g. one per distinct term.
// Record is a container-defined value; the framework routes it to the
// container's AddRecord method.
type EncodedRecord struct {
	Record any
}

// EncodedQuery is the query-side physical representation of one assignment.
// Using core.QueryKey avoids interface boxing for string and int64 lookups.
type EncodedQuery = core.QueryKey

// AssignmentAppender is an optional fast-path interface implemented by encoders
// that can append encoded queries directly into a caller-owned scratch slice
// with zero per-call slice allocation.
type AssignmentAppender interface {
	AppendAssignment(value interface{}, dst []EncodedQuery) ([]EncodedQuery, error)
}

// ExplainDetailFormatter is an optional interface that a PredicateEncoder can
// implement to customize the human-readable PredicateExplain.Detail string
// emitted by ExplainDocument on both hits and misses.
//
// Truth invariance: ExplainDocument always computes hit/miss, PredicateStatus,
// Satisfied, and MatchedDetails strictly from the container's registered
// segment.RecordMatcher (IndexDef.Match). Returning "" preserves the default
// Detail text generated from matchedDetails.
type ExplainDetailFormatter interface {
	FormatExplainDetail(expr *core.Constraint, rawAssignment any, records []EncodedRecord, queries []EncodedQuery, matchedDetails []string) string
}

// PredicateEncoder is the single translation boundary between business values
// and physical index keys. Builders call EncodeConstraint; query engines call
// EncodeAssignment. Segment code consumes the already-encoded records. Encoders
// are compiled once with the schema and then reused; implementations must be
// safe for concurrent EncodeAssignment calls after construction.
type PredicateEncoder interface {
	// EncodeConstraint converts one stored constraint to container-specific records.
	EncodeConstraint(expr *core.Constraint) ([]EncodedRecord, error)
	// EncodeAssignment converts query values for one field to container lookups.
	EncodeAssignment(value interface{}) ([]EncodedQuery, error)
}

// FieldCodec is the compiled runtime representation for one schema field.
// It binds the schema map key to its canonical option and reusable encoder.
type FieldCodec struct {
	Field   core.FieldName
	Option  core.FieldOption
	Encoder PredicateEncoder
}

// SchemaCodec is a compiled schema. Build and query paths should construct it
// once per schema/load and then reuse the per-field encoders instead of creating
// encoders inside hot document/query loops.
type SchemaCodec struct {
	fields     map[core.FieldName]FieldCodec
	schemaHash string
}

// NewSchemaCodec validates a schema and compiles one encoder per field.
func NewSchemaCodec(schema core.Schema) (*SchemaCodec, error) {
	codec := &SchemaCodec{fields: make(map[core.FieldName]FieldCodec, len(schema))}
	fields, err := core.NormalizeSchema(schema)
	if err != nil {
		return nil, err
	}
	for _, field := range fields {
		encoder, err := NewPredicateEncoder(field.Field, field.Option)
		if err != nil {
			return nil, fmt.Errorf("field %s encoder: %w", field.Field, err)
		}
		codec.fields[field.Field] = FieldCodec{Field: field.Field, Option: field.Option, Encoder: encoder}
	}
	codec.schemaHash, err = core.ComputeSchemaHash(schema)
	if err != nil {
		return nil, err
	}
	return codec, nil
}

// SchemaHash returns the canonical fingerprint of this compiled schema.
func (c *SchemaCodec) SchemaHash() string {
	if c == nil {
		return ""
	}
	return c.schemaHash
}

// Field returns the compiled codec for one field.
func (c *SchemaCodec) Field(field core.FieldName) (FieldCodec, bool) {
	if c == nil {
		return FieldCodec{}, false
	}
	codec, ok := c.fields[field]
	return codec, ok
}

// Fields returns every compiled field codec ordered by field name. The stable
// ordering makes it the single source of truth for schema iteration (e.g. the
// builder uses it to register fields), keeping built segments deterministic.
func (c *SchemaCodec) Fields() []FieldCodec {
	if c == nil {
		return nil
	}
	out := make([]FieldCodec, 0, len(c.fields))
	for _, fc := range c.fields {
		out = append(out, fc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

// EncoderFactory constructs a PredicateEncoder from a field and its option.
type EncoderFactory func(field core.FieldName, option core.FieldOption) (PredicateEncoder, error)

var (
	predicateEncoderMu        sync.RWMutex
	predicateEncoderFactories = map[string]EncoderFactory{}
)

func init() {
	RegisterPredicateEncoder(core.IndexNameDefault, func(core.FieldName, core.FieldOption) (PredicateEncoder, error) {
		return newExactTermEncoder("default")
	})
	RegisterPredicateEncoder("number", func(core.FieldName, core.FieldOption) (PredicateEncoder, error) {
		return newExactTermEncoder("number")
	})
	RegisterPredicateEncoder(core.IndexNameACMatcher, func(core.FieldName, core.FieldOption) (PredicateEncoder, error) { return ACEncoder{}, nil })
	RegisterPredicateEncoder(core.IndexNameExtendRange, func(core.FieldName, core.FieldOption) (PredicateEncoder, error) { return RangeEncoder{}, nil })
}

// RegisterPredicateEncoder installs or replaces the encoder factory for an
// index type. Safe for concurrent use.
func RegisterPredicateEncoder(container string, factory EncoderFactory) {
	predicateEncoderMu.Lock()
	defer predicateEncoderMu.Unlock()
	predicateEncoderFactories[container] = factory
}

// NewPredicateEncoder creates the encoder specified by FieldOption.Encoder.
// If empty, it uses the default exact-term encoder. Encoder and IndexType are independent
// choices — Encoder describes how values become physical keys, IndexType
// describes how those keys are stored and queried.
func NewPredicateEncoder(field core.FieldName, option core.FieldOption) (PredicateEncoder, error) {
	normalized, err := core.NormalizeFieldOption(field, option)
	if err != nil {
		return nil, err
	}
	encoder := normalized.Encoder
	predicateEncoderMu.RLock()
	factory, ok := predicateEncoderFactories[encoder]
	predicateEncoderMu.RUnlock()
	if !ok || factory == nil {
		return nil, fmt.Errorf("%w: %s", core.ErrUnknownContainer, encoder)
	}
	return factory(field, normalized)
}

func newExactTermEncoder(tokenizerName string) (PredicateEncoder, error) {
	tokenizer, ok := NewValueTokenizer(tokenizerName)
	if !ok {
		return nil, fmt.Errorf("%w: %s", core.ErrFieldIndexMissing, tokenizerName)
	}
	return ExactTermEncoder{tokenizer: tokenizer}, nil
}

// ExactTermEncoder adapts ValueTokenizer to the PredicateEncoder contract for
// dictionary/posting-list backed fields.
type ExactTermEncoder struct {
	tokenizer ValueTokenizer
}

func (e ExactTermEncoder) EncodeConstraint(expr *core.Constraint) ([]EncodedRecord, error) {
	if expr == nil {
		return nil, fmt.Errorf("nil value expression")
	}
	if expr.Operator != core.ValueOpEQ {
		return nil, fmt.Errorf("%w: exact term encoder only supports EQ, got %d", core.ErrUnsupportedPredicate, expr.Operator)
	}
	terms, err := e.tokenizer.TokenizeValue(expr.Value)
	if err != nil {
		return nil, err
	}
	terms = util.DistinctString(terms)
	out := make([]EncodedRecord, 0, len(terms))
	for _, term := range terms {
		out = append(out, EncodedRecord{Record: term})
	}
	return out, nil
}

func (e ExactTermEncoder) EncodeAssignment(value interface{}) ([]EncodedQuery, error) {
	return e.AppendAssignment(value, nil)
}

func (e ExactTermEncoder) AppendAssignment(value interface{}, dst []EncodedQuery) ([]EncodedQuery, error) {
	if fast, ok := e.tokenizer.(fastQueryTokenizer); ok {
		return fast.appendAssignKeys(value, dst)
	}
	terms, err := e.tokenizer.TokenizeAssign(value)
	if err != nil {
		return dst, err
	}
	terms = util.DistinctString(terms)
	for _, term := range terms {
		dst = append(dst, core.StringQueryKey(term))
	}
	return dst, nil
}

// fastQueryTokenizer lets built-in tokenizers append string QueryKeys straight
// into the engine's scratch slice without intermediate []int64 or []string allocs.
type fastQueryTokenizer interface {
	appendAssignKeys(v interface{}, dst []EncodedQuery) ([]EncodedQuery, error)
}

// RangeEncoder translates range predicates into closed integer intervals and
// query assignments into a single stabbing point for the ext_range container.
type RangeEncoder struct{}

func (RangeEncoder) EncodeConstraint(expr *core.Constraint) ([]EncodedRecord, error) {
	if expr == nil {
		return nil, fmt.Errorf("nil value expression")
	}
	intervals, err := ParseRangeExpr(expr.Operator, expr.Value)
	if err != nil {
		return nil, err
	}
	out := make([]EncodedRecord, 0, len(intervals))
	for _, iv := range intervals {
		out = append(out, EncodedRecord{Record: core.RangeRecord{Lo: iv.Lo, Hi: iv.Hi}})
	}
	return out, nil
}

func (RangeEncoder) EncodeAssignment(value interface{}) ([]EncodedQuery, error) {
	return (RangeEncoder{}).AppendAssignment(value, nil)
}

func (RangeEncoder) AppendAssignment(value interface{}, dst []EncodedQuery) ([]EncodedQuery, error) {
	// Zero-alloc fast path for single scalar integers (most common range query).
	switch v := value.(type) {
	case nil:
		return dst, nil
	case int:
		return append(dst, core.Int64QueryKey(int64(v))), nil
	case int64:
		return append(dst, core.Int64QueryKey(v)), nil
	case int32:
		return append(dst, core.Int64QueryKey(int64(v))), nil
	}
	points, err := ParseRangePoints(value)
	if err != nil {
		return dst, err
	}
	for _, pt := range points {
		dst = append(dst, core.Int64QueryKey(pt))
	}
	return dst, nil
}

// ACEncoder translates build-side patterns and query-side text for the AC
// matcher container. AC patterns are still stored as term postings so the
// segment writer can build the automaton from the same term dictionary.
type ACEncoder struct{}

func (ACEncoder) EncodeConstraint(expr *core.Constraint) ([]EncodedRecord, error) {
	if expr == nil {
		return nil, fmt.Errorf("nil value expression")
	}
	if expr.Operator != core.ValueOpEQ {
		return nil, fmt.Errorf("%w: ac encoder only supports EQ, got %d", core.ErrUnsupportedPredicate, expr.Operator)
	}
	patterns, err := ValuesToStrings(expr.Value)
	if err != nil {
		return nil, err
	}
	patterns = util.DistinctString(patterns)
	out := make([]EncodedRecord, 0, len(patterns))
	for _, pattern := range patterns {
		if pattern == "" {
			return nil, fmt.Errorf("%w: ac_matcher empty pattern is not allowed", core.ErrEmptyConstraint)
		}
		if !utf8.ValidString(pattern) {
			return nil, fmt.Errorf("ac_matcher pattern is not valid UTF-8")
		}
		out = append(out, EncodedRecord{Record: pattern})
	}
	return out, nil
}

func (ACEncoder) EncodeAssignment(value interface{}) ([]EncodedQuery, error) {
	return (ACEncoder{}).AppendAssignment(value, nil)
}

func (ACEncoder) AppendAssignment(value interface{}, dst []EncodedQuery) ([]EncodedQuery, error) {
	if s, ok := value.(string); ok {
		return append(dst, core.StringQueryKey(s)), nil
	}
	parts, err := ValuesToStrings(value)
	if err != nil {
		return dst, err
	}
	if len(parts) == 0 {
		return dst, nil
	}
	return append(dst, core.StringQueryKey(strings.Join(parts, " "))), nil
}
