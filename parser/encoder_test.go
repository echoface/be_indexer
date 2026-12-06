package parser

import (
	"math"
	"testing"

	"github.com/echoface/be_indexer/core"
)

func TestExactTermEncoderUsesTokenizerInBothDirections(t *testing.T) {
	enc, err := NewPredicateEncoder("age", core.FieldOption{IndexType: core.IndexNameDefault, Encoder: "number"})
	if err != nil {
		t.Fatal(err)
	}
	// Exact integer float (e.g. JSON-decoded 18.0) is accepted; fractional floats are rejected.
	postings, err := enc.EncodeConstraint(&core.Constraint{Incl: true, Operator: core.ValueOpEQ, Value: []interface{}{"18", 18.0}})
	if err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 || postings[0].Record != "18" {
		t.Fatalf("unexpected build postings: %#v", postings)
	}
	if _, err := enc.EncodeConstraint(&core.Constraint{Incl: true, Operator: core.ValueOpEQ, Value: 18.9}); err == nil {
		t.Fatalf("expected error for fractional float 18.9")
	}
	if _, err := enc.EncodeConstraint(&core.Constraint{Incl: true, Operator: core.ValueOpEQ, Value: uint64(math.MaxInt64) + 1}); err == nil {
		t.Fatalf("expected error for uint64 overflow")
	}
	queries, err := enc.EncodeAssignment("18")
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0].Str != "18" {
		t.Fatalf("unexpected query keys: %#v", queries)
	}
}

func TestRangeEncoderBuildAndQuery(t *testing.T) {
	enc, err := NewPredicateEncoder("age", core.FieldOption{IndexType: core.IndexNameExtendRange, Encoder: core.IndexNameExtendRange})
	if err != nil {
		t.Fatal(err)
	}
	postings, err := enc.EncodeConstraint(&core.Constraint{Incl: true, Operator: core.ValueOpGT, Value: 18})
	if err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 {
		t.Fatalf("unexpected range postings: %#v", postings)
	}
	rr, ok := postings[0].Record.(core.RangeRecord)
	if !ok || rr.Lo != 19 {
		t.Fatalf("unexpected range postings: %#v", postings)
	}
	// Multi-point assignment support
	queries, err := enc.EncodeAssignment([]int{25, 30, 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[0].Int != 25 || queries[1].Int != 30 {
		t.Fatalf("unexpected range query: %#v", queries)
	}
}

func TestACEncoderBuildAndQuery(t *testing.T) {
	enc, err := NewPredicateEncoder("keyword", core.FieldOption{IndexType: core.IndexNameACMatcher, Encoder: core.IndexNameACMatcher})
	if err != nil {
		t.Fatal(err)
	}
	postings, err := enc.EncodeConstraint(&core.Constraint{Incl: true, Operator: core.ValueOpEQ, Value: []string{"apple", "banana"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(postings) != 2 || postings[0].Record != "apple" || postings[1].Record != "banana" {
		t.Fatalf("unexpected ac postings: %#v", postings)
	}
	queries, err := enc.EncodeAssignment([]string{"I love", "apple"})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0].Str != "I love apple" {
		t.Fatalf("unexpected ac query: %#v", queries)
	}
}
