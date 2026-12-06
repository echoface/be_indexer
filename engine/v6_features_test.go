package engine_test

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"sort"
	"testing"

	be "github.com/echoface/be_indexer"
	"github.com/echoface/be_indexer/container/geo"
	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/oracle"
)

func TestContextCancellationAndMaxSteps(t *testing.T) {
	schema := be.Schema{
		"a": {IndexType: be.IndexNameDefault, Encoder: "number"},
	}
	docs := make([]*be.Document, 0, 1000)
	for i := 1; i <= 1000; i++ {
		docs = append(docs, be.NewDocument(be.DocID(i)).AddConjunction(
			be.NewConjunction().In("a", 1),
		))
	}
	var buf bytes.Buffer
	if err := be.BuildSegment(&buf, schema, docs, be.BuildSegmentOptions{}); err != nil {
		t.Fatal(err)
	}
	sr, err := be.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := be.NewEngine(schema, []*be.SegmentReader{sr})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Pre-cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.Retrieve(be.Assignments{"a": 1}, be.WithContext(ctx)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Step limit guardrail
	if _, err := eng.Retrieve(be.Assignments{"a": 1}, be.WithMaxSteps(5)); !errors.Is(err, be.ErrQueryStepLimitExceeded) {
		t.Fatalf("expected ErrQueryStepLimitExceeded, got %v", err)
	}
}

func TestRangeNewOperatorsAndMultiValueShadowOracle(t *testing.T) {
	schema := be.Schema{
		"age": {IndexType: be.IndexNameExtendRange, Encoder: be.IndexNameExtendRange},
		"tag": {IndexType: be.IndexNameDefault},
	}
	rng := rand.New(rand.NewSource(42))
	var docs []*be.Document
	tags := []string{"a", "b", "c"}
	for id := 1; id <= 150; id++ {
		doc := be.NewDocument(be.DocID(id))
		numCons := 1 + rng.Intn(4)
		for c := 0; c < numCons; c++ {
			conj := be.NewConjunction()
			switch rng.Intn(6) {
			case 0:
				conj.GreaterOrEqual("age", int64(rng.Intn(50)))
			case 1:
				conj.LessOrEqual("age", int64(rng.Intn(50)))
			case 2:
				lo := int64(rng.Intn(30))
				conj.Between("age", lo, lo+int64(rng.Intn(20)))
			case 3:
				lo := int64(rng.Intn(30))
				conj.NotBetween("age", lo, lo+int64(rng.Intn(10)))
			case 4:
				conj.ExcludeGTE("age", int64(30+rng.Intn(20)))
			case 5:
				conj.ExcludeLTE("age", int64(rng.Intn(20)))
			}
			if rng.Intn(2) == 0 {
				conj.Include("tag", tags[rng.Intn(len(tags))])
			}
			doc.AddConjunction(conj)
		}
		docs = append(docs, doc)
	}

	var buf bytes.Buffer
	if err := be.BuildSegment(&buf, schema, docs, be.BuildSegmentOptions{}); err != nil {
		t.Fatal(err)
	}
	sr, err := be.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := be.NewEngine(schema, []*be.SegmentReader{sr})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	for q := 0; q < 100; q++ {
		assigns := be.Assignments{
			"tag": tags[rng.Intn(len(tags))],
		}
		// Mix single-point and multi-point range queries.
		if q%2 == 0 {
			assigns["age"] = rng.Intn(60)
		} else {
			assigns["age"] = []int{rng.Intn(60), rng.Intn(60), rng.Intn(60)}
		}
		want, err := oracle.MatchDocuments(docs, assigns)
		if err != nil {
			t.Fatal(err)
		}
		gotSet, err := eng.Retrieve(assigns)
		if err != nil {
			t.Fatal(err)
		}
		var got core.DocIDList
		gotSet.ForEach(func(id core.DocID) { got = append(got, id) })
		sort.Sort(got)
		if len(got) != len(want) {
			t.Fatalf("query %d (%v): got %v want %v", q, assigns, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("query %d (%v): got %v want %v", q, assigns, got, want)
			}
		}
	}
}

func TestExplainDocumentAllContainers(t *testing.T) {
	schema := be.Schema{
		"city":    {IndexType: be.IndexNameDefault},
		"age":     {IndexType: be.IndexNameExtendRange, Encoder: be.IndexNameExtendRange},
		"keyword": {IndexType: be.IndexNameACMatcher, Encoder: be.IndexNameACMatcher},
		"loc":     {IndexType: be.IndexNameDefault, Encoder: geo.EncoderName},
	}
	doc := be.NewDocument(42).AddConjunction(
		be.NewConjunction().
			In("city", "bj").
			GreaterOrEqual("age", 18).
			In("keyword", "golang").
			In("loc", geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}),
	)

	exp, err := be.ExplainDocument(schema, doc, be.Assignments{
		"city":    "bj",
		"age":     25,
		"keyword": "I write golang code",
		"loc":     geo.GeoQuery{Lat: 39.905, Lng: 116.408},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Matched || len(exp.Conjunctions) != 1 || !exp.Conjunctions[0].Matched {
		t.Fatalf("expected full match, got:\n%s", exp.String())
	}

	// Missing age + wrong city
	expMiss, err := be.ExplainDocument(schema, doc, be.Assignments{
		"city":    "sh",
		"keyword": "golang",
		"loc":     geo.GeoQuery{Lat: 39.905, Lng: 116.408},
	})
	if err != nil {
		t.Fatal(err)
	}
	if expMiss.Matched {
		t.Fatalf("expected miss, got:\n%s", expMiss.String())
	}
	statuses := map[core.FieldName]be.PredicateStatus{}
	for _, p := range expMiss.Conjunctions[0].Predicates {
		statuses[p.Field] = p.Status
	}
	if statuses["city"] != oracle.PredicateMismatch || statuses["age"] != oracle.PredicateMissingField {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
}
