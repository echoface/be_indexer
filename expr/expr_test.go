package expr_test

import (
	"bytes"
	"errors"
	"testing"

	be "github.com/echoface/be_indexer/v2"
	"github.com/echoface/be_indexer/v2/expr"
)

func TestCompileAndRetrieveEndToEnd(t *testing.T) {
	schema := be.Schema{
		"city": {IndexType: be.IndexNameDefault},
		"tier": {IndexType: be.IndexNameDefault, Encoder: "number"},
		"age":  {IndexType: be.IndexNameExtendRange, Encoder: be.IndexNameExtendRange},
		"os":   {IndexType: be.IndexNameDefault},
	}

	// (city IN ["bj","sh"] OR tier = 1) AND (age >= 18 AND age < 35) AND NOT (os = "bot")
	rule := expr.And(
		expr.Or(expr.In("city", []string{"bj", "sh"}), expr.Eq("tier", 1)),
		expr.GTE("age", 18),
		expr.LT("age", 35),
		expr.Not(expr.Eq("os", "bot")),
	)
	doc1, err := expr.Compile(1, rule, expr.CompileOptions{})
	if err != nil {
		t.Fatalf("compile doc1: %v", err)
	}
	if len(doc1.Cons) != 2 {
		t.Fatalf("expected 2 DNF conjunctions, got %d", len(doc1.Cons))
	}

	// Contradictory range (age > 30 AND age < 20) OR city = "gz" -> simplifies to 1 clause
	doc2, err := expr.Compile(2, expr.Or(
		expr.And(expr.GT("age", 30), expr.LT("age", 20)),
		expr.Eq("city", "gz"),
	), expr.CompileOptions{})
	if err != nil {
		t.Fatalf("compile doc2: %v", err)
	}
	if len(doc2.Cons) != 1 {
		t.Fatalf("expected contradictory branch pruned to 1 conjunction, got %d", len(doc2.Cons))
	}

	var buf bytes.Buffer
	if err := be.BuildSegment(&buf, schema, []*be.Document{doc1, doc2}, be.BuildSegmentOptions{}); err != nil {
		t.Fatalf("build segment: %v", err)
	}
	sr, err := be.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	eng, err := be.NewEngine(schema, []*be.SegmentReader{sr})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer eng.Close()

	// Matches doc1 via city="bj" & age=18 (inclusive boundary)
	res, err := eng.Retrieve(be.Assignments{"city": "bj", "age": 18, "os": "ios"})
	if err != nil || !res.Contains(1) || res.Contains(2) {
		t.Fatalf("unexpected match for age=18: err=%v card=%d", err, res.Cardinality())
	}
	// Fails doc1 at age=35 (strict < 35)
	res, err = eng.Retrieve(be.Assignments{"city": "bj", "age": 35, "os": "ios"})
	if err != nil || res.Contains(1) {
		t.Fatalf("age=35 should not match < 35")
	}
	// Vetoed by NOT(os="bot")
	res, err = eng.Retrieve(be.Assignments{"city": "bj", "age": 25, "os": "bot"})
	if err != nil || res.Contains(1) {
		t.Fatalf("os=bot should be vetoed")
	}
	// Matches doc1 via tier=1 branch & multi-value age=[10, 34]
	res, err = eng.Retrieve(be.Assignments{"tier": 1, "age": []int{10, 34}})
	if err != nil || !res.Contains(1) {
		t.Fatalf("tier=1 & age=[10,34] should match doc1")
	}
	// Matches doc2 via city="gz"
	res, err = eng.Retrieve(be.Assignments{"city": "gz"})
	if err != nil || !res.Contains(2) {
		t.Fatalf("city=gz should match doc2")
	}
}

func TestCompileClauseExplosionGuard(t *testing.T) {
	// 2^10 = 1024 clauses > MaxConjunctions=16
	var terms []expr.Expr
	for i := 0; i < 10; i++ {
		terms = append(terms, expr.Or(expr.Eq("f", i*2), expr.Eq("f", i*2+1)))
	}
	_, err := expr.Compile(1, expr.And(terms...), expr.CompileOptions{MaxConjunctions: 16})
	if !errors.Is(err, expr.ErrClauseExplosion) {
		t.Fatalf("expected ErrClauseExplosion, got %v", err)
	}
}
