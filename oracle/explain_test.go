package oracle_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/echoface/be_indexer/v2"
	_ "github.com/echoface/be_indexer/v2/container/fst"
	"github.com/echoface/be_indexer/v2/container/geo"
	_ "github.com/echoface/be_indexer/v2/container/mph"
	"github.com/echoface/be_indexer/v2/core"
	example "github.com/echoface/be_indexer/v2/examples/custom_container"
	"github.com/echoface/be_indexer/v2/oracle"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

func evalRealEngine(t *testing.T, schema be_indexer.Schema, doc *be_indexer.Document, assigns be_indexer.Assignments, buildOpts be_indexer.BuildSegmentOptions, qOpts ...be_indexer.QueryOption) (matched bool, buildErr error, queryErr error) {
	t.Helper()
	var buf bytes.Buffer
	if err := be_indexer.BuildSegment(&buf, schema, []*be_indexer.Document{doc}, buildOpts); err != nil {
		return false, err, nil
	}
	sr, err := be_indexer.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewSegmentReader: %v", err)
	}
	defer sr.Close()
	eng, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{sr})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()
	res, err := eng.Retrieve(assigns, qOpts...)
	if err != nil {
		return false, nil, err
	}
	return res.Contains(doc.ID), nil, nil
}

func TestExplainDocument_CustomPrefixContainerParity(t *testing.T) {
	// Test BOTH:
	// 1. Custom container with its own encoder
	// 2. Custom container paired with DefaultEncoder (proving match
	//    semantics live on IndexDef, not PredicateEncoder!)
	schemas := []struct {
		name   string
		schema be_indexer.Schema
	}{
		{
			name: "example_prefix_with_example_encoder",
			schema: be_indexer.Schema{
				"path": {IndexType: example.IndexName, Encoder: example.IndexName},
			},
		},
		{
			name: "example_prefix_with_default_encoder",
			schema: be_indexer.Schema{
				"path": {IndexType: example.IndexName, Encoder: "default"},
			},
		},
	}

	for _, sc := range schemas {
		t.Run(sc.name, func(t *testing.T) {
			doc := be_indexer.NewDocument(10).AddConjunction(
				be_indexer.NewConjunction().
					In("path", "gol").
					NotIn("path", "golang/admin"),
			)

			// 1. Prefix hit ("gol" prefixes "golang")
			qHit := be_indexer.Assignments{"path": "golang"}
			realHit, bErr, qErr := evalRealEngine(t, sc.schema, doc, qHit, be_indexer.BuildSegmentOptions{})
			if bErr != nil || qErr != nil || !realHit {
				t.Fatalf("real engine expected hit: real=%v buildErr=%v queryErr=%v", realHit, bErr, qErr)
			}
			exp, err := be_indexer.ExplainDocument(sc.schema, doc, qHit)
			if err != nil {
				t.Fatalf("ExplainDocument: %v", err)
			}
			if !exp.Valid || !exp.Matched {
				t.Fatalf("expected Valid=true Matched=true, got:\n%s", exp.String())
			}
			if len(exp.Conjunctions[0].Predicates) != 2 {
				t.Fatalf("unexpected predicate count: %d", len(exp.Conjunctions[0].Predicates))
			}
			inc := exp.Conjunctions[0].Predicates[0]
			if inc.Status != be_indexer.PredicateMatched || !strings.Contains(inc.Detail, `prefix "gol" matched "golang"`) {
				t.Fatalf("unexpected include explain: %+v", inc)
			}

			// 2. Exclude prefix veto ("golang/admin" prefixes "golang/admin/users")
			qVeto := be_indexer.Assignments{"path": "golang/admin/users"}
			realVeto, bErr, qErr := evalRealEngine(t, sc.schema, doc, qVeto, be_indexer.BuildSegmentOptions{})
			if bErr != nil || qErr != nil || realVeto {
				t.Fatalf("real engine expected veto: real=%v buildErr=%v queryErr=%v", realVeto, bErr, qErr)
			}
			expVeto, err := be_indexer.ExplainDocument(sc.schema, doc, qVeto)
			if err != nil {
				t.Fatalf("ExplainDocument veto: %v", err)
			}
			if !expVeto.Valid || expVeto.Matched {
				t.Fatalf("expected Valid=true Matched=false, got:\n%s", expVeto.String())
			}
			excl := expVeto.Conjunctions[0].Predicates[1]
			if excl.Status != be_indexer.PredicateVetoed || !strings.Contains(excl.Detail, `prefix "golang/admin"`) {
				t.Fatalf("unexpected exclude explain: %+v", excl)
			}

			// 3. Miss ("rust")
			qMiss := be_indexer.Assignments{"path": "rust"}
			realMiss, bErr, qErr := evalRealEngine(t, sc.schema, doc, qMiss, be_indexer.BuildSegmentOptions{})
			if bErr != nil || qErr != nil || realMiss {
				t.Fatalf("real engine expected miss: real=%v buildErr=%v queryErr=%v", realMiss, bErr, qErr)
			}
			expMiss, err := be_indexer.ExplainDocument(sc.schema, doc, qMiss)
			if err != nil {
				t.Fatalf("ExplainDocument miss: %v", err)
			}
			if !expMiss.Valid || expMiss.Matched {
				t.Fatalf("expected Valid=true Matched=false, got:\n%s", expMiss.String())
			}
		})
	}
}

func TestExplainDocument_FailClosedOnMissingMatcherAndUnknownIndex(t *testing.T) {
	const customNoMatcher = "test_container_without_matcher"
	if !segment.HasIndex(customNoMatcher) {
		segment.RegisterIndex(customNoMatcher, segment.IndexDef{
			Reader:  func(b []byte) (segment.IndexReader, error) { return nil, nil },
			Builder: func(env segment.BuilderEnv) segment.IndexBuilder { return nil },
			// Match intentionally nil!
		})
	}

	doc := be_indexer.NewDocument(1).AddConjunction(
		be_indexer.NewConjunction().In("f", "val"),
	)

	_, err := be_indexer.ExplainDocument(
		be_indexer.Schema{"f": {IndexType: customNoMatcher}},
		doc,
		be_indexer.Assignments{"f": "val"},
	)
	if !errors.Is(err, be_indexer.ErrExplainUnsupported) {
		t.Fatalf("expected ErrExplainUnsupported when IndexDef.Match is nil, got %v", err)
	}

	_, err = be_indexer.ExplainDocument(
		be_indexer.Schema{"f": {IndexType: "totally_unregistered_index"}},
		doc,
		be_indexer.Assignments{"f": "val"},
	)
	if !errors.Is(err, be_indexer.ErrUnknownContainer) {
		t.Fatalf("expected ErrUnknownContainer for unregistered IndexType, got %v", err)
	}
}

func TestExplainDocument_ACMatchDetails(t *testing.T) {
	schema := be_indexer.Schema{
		"kw": {IndexType: be_indexer.IndexNameACMatcher, Encoder: be_indexer.IndexNameACMatcher},
	}
	doc := be_indexer.NewDocument(7).AddConjunction(
		be_indexer.NewConjunction().In("kw", []string{"sale", "flash", "vip"}),
	)
	exp, err := be_indexer.ExplainDocument(schema, doc, be_indexer.Assignments{
		"kw": "today big flash sale event",
	})
	if err != nil {
		t.Fatalf("ExplainDocument: %v", err)
	}
	if !exp.Valid || !exp.Matched {
		t.Fatalf("expected match, got:\n%s", exp.String())
	}
	pe := exp.Conjunctions[0].Predicates[0]
	if len(pe.MatchedDetails) != 2 {
		t.Fatalf("expected 2 matched patterns (sale & flash), got %v", pe.MatchedDetails)
	}
	if !strings.Contains(pe.Detail, `matched pattern "sale"`) || !strings.Contains(pe.Detail, `matched pattern "flash"`) {
		t.Fatalf("expected both patterns in Detail, got %q", pe.Detail)
	}
}

func TestExplainDocument_IgnoreUnindexedFieldsParity(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
	}
	// Conjunction 0 has indexed city + unindexed extra;
	// Conjunction 1 has ONLY unindexed extra (collapses to K=0 wildcard when ignored!).
	doc1 := be_indexer.NewDocument(1).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj").In("extra", "foo"),
	)
	doc2 := be_indexer.NewDocument(2).AddConjunction(
		be_indexer.NewConjunction().In("extra", "only_unindexed"),
	)
	q := be_indexer.Assignments{"city": "bj"}

	// 1. Default IgnoreUnindexedFields=false -> build fails, Explain reports Valid=false, Matched=false
	_, bErr, _ := evalRealEngine(t, schema, doc1, q, be_indexer.BuildSegmentOptions{IgnoreUnindexedFields: false})
	if bErr == nil {
		t.Fatalf("expected build error when IgnoreUnindexedFields=false")
	}
	expStrict, err := be_indexer.ExplainDocument(schema, doc1, q)
	if err != nil {
		t.Fatalf("ExplainDocument: %v", err)
	}
	if expStrict.Valid || expStrict.Matched || expStrict.BuildErr == nil {
		t.Fatalf("expected Valid=false Matched=false BuildErr!=nil, got:\n%s", expStrict.String())
	}

	// 2. IgnoreUnindexedFields=true -> real engine matches BOTH doc1 (K=1) and doc2 (K=0)!
	for _, tc := range []struct {
		doc   *be_indexer.Document
		wantK int
	}{
		{doc1, 1},
		{doc2, 0},
	} {
		realHit, bErr, qErr := evalRealEngine(t, schema, tc.doc, q, be_indexer.BuildSegmentOptions{IgnoreUnindexedFields: true})
		if bErr != nil || qErr != nil || !realHit {
			t.Fatalf("doc %d real engine expected hit: hit=%v bErr=%v qErr=%v", tc.doc.ID, realHit, bErr, qErr)
		}
		exp, err := be_indexer.ExplainDocument(schema, tc.doc, q, be_indexer.WithExplainIgnoreUnindexedFields(true))
		if err != nil {
			t.Fatalf("doc %d ExplainDocument: %v", tc.doc.ID, err)
		}
		if !exp.Valid || !exp.Matched || exp.Conjunctions[0].K != tc.wantK {
			t.Fatalf("doc %d expected Valid=true Matched=true K=%d, got:\n%s", tc.doc.ID, tc.wantK, exp.String())
		}
		foundIgnored := false
		for _, pe := range exp.Conjunctions[0].Predicates {
			if pe.Field == "extra" && pe.Status == be_indexer.PredicateIgnoredUnindexed && pe.Satisfied {
				foundIgnored = true
			}
		}
		if !foundIgnored {
			t.Fatalf("doc %d expected PredicateIgnoredUnindexed on extra:\n%s", tc.doc.ID, exp.String())
		}
	}
}

func TestExplainDocument_ExcludeConstraintEncodeErrorRejectsDocument(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"age":  {IndexType: be_indexer.IndexNameDefault, Encoder: "number"},
	}

	// Conjunction 0: valid include city="bj" + INVALID exclude age="not-a-number"
	// Conjunction 1: completely valid city="bj"
	// Real builder rejects the ENTIRE document atomically!
	doc := be_indexer.NewDocument(5).
		AddConjunction(be_indexer.NewConjunction().In("city", "bj").NotIn("age", "not-a-number")).
		AddConjunction(be_indexer.NewConjunction().In("city", "bj"))

	q := be_indexer.Assignments{"city": "bj", "age": 20}
	_, bErr, _ := evalRealEngine(t, schema, doc, q, be_indexer.BuildSegmentOptions{})
	if bErr == nil {
		t.Fatalf("expected build failure for invalid Exclude constraint")
	}

	exp, err := be_indexer.ExplainDocument(schema, doc, q)
	if err != nil {
		t.Fatalf("ExplainDocument: %v", err)
	}
	if exp.Valid || exp.Matched || exp.BuildErr == nil {
		t.Fatalf("expected Valid=false Matched=false BuildErr!=nil, got:\n%s", exp.String())
	}
	if exp.Conjunctions[0].Matched {
		t.Fatalf("conjunction 0 with invalid Exclude must not match:\n%s", exp.String())
	}
	// Verify the invalid Exclude predicate itself is marked Satisfied=false + PredicateEncodeError
	foundBadExcl := false
	for _, pe := range exp.Conjunctions[0].Predicates {
		if pe.Field == "age" && !pe.Include {
			foundBadExcl = true
			if pe.Status != be_indexer.PredicateEncodeError || pe.Satisfied {
				t.Fatalf("expected encode_error & satisfied=false for invalid Exclude, got %+v", pe)
			}
		}
	}
	if !foundBadExcl {
		t.Fatalf("missing age exclude predicate in explain")
	}
}

func TestExplainDocument_AssignmentEncodeErrorDefaultVsSkip(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"age":  {IndexType: be_indexer.IndexNameDefault, Encoder: "number"},
	}
	doc := be_indexer.NewDocument(9).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj").NotIn("age", 20),
	)
	badQuery := be_indexer.Assignments{"city": "bj", "age": "not-an-int"}

	// Default (fail-fast): both real engine and ExplainDocument return an error!
	_, _, realDefaultErr := evalRealEngine(t, schema, doc, badQuery, be_indexer.BuildSegmentOptions{})
	if realDefaultErr == nil {
		t.Fatalf("expected default real engine error on invalid assignment")
	}
	if _, err := be_indexer.ExplainDocument(schema, doc, badQuery); err == nil {
		t.Fatalf("expected default ExplainDocument error on invalid assignment")
	}

	// Opt-in SkipInvalidFields: skips failing "age" assignment -> Exclude bypassed -> MATCHES!
	realSkip, bErr, qErr := evalRealEngine(t, schema, doc, badQuery, be_indexer.BuildSegmentOptions{}, be_indexer.WithSkipInvalidFields())
	if bErr != nil || qErr != nil || !realSkip {
		t.Fatalf("real engine SkipInvalidFields expected match: hit=%v bErr=%v qErr=%v", realSkip, bErr, qErr)
	}
	expSkip, err := be_indexer.ExplainDocument(schema, doc, badQuery, be_indexer.WithExplainSkipInvalidFields(true))
	if err != nil {
		t.Fatalf("ExplainDocument SkipInvalidFields: %v", err)
	}
	if !expSkip.Valid || !expSkip.Matched {
		t.Fatalf("expected Valid=true Matched=true with SkipInvalidFields, got:\n%s", expSkip.String())
	}
	if !strings.Contains(expSkip.String(), "exclude bypassed") {
		t.Fatalf("expected explicit exclude bypassed warning in detail:\n%s", expSkip.String())
	}
}

func TestExplainDocument_BuildValidationParity(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
	}
	q := be_indexer.Assignments{"city": "bj"}

	// 1. Duplicate Include on same field
	dupConj := be_indexer.NewConjunction()
	dupConj.Constraints["city"] = []*core.Constraint{
		{Operator: core.ValueOpEQ, Value: "bj", Incl: true},
		{Operator: core.ValueOpEQ, Value: "sh", Incl: true},
	}
	dupDoc := be_indexer.NewDocument(1).AddConjunction(dupConj)
	if _, bErr, _ := evalRealEngine(t, schema, dupDoc, q, be_indexer.BuildSegmentOptions{}); bErr == nil {
		t.Fatalf("expected build failure for duplicate Include")
	}
	expDup, err := be_indexer.ExplainDocument(schema, dupDoc, q)
	if err != nil {
		t.Fatalf("ExplainDocument dup: %v", err)
	}
	if expDup.Valid || expDup.Matched || expDup.BuildErr == nil {
		t.Fatalf("expected Valid=false Matched=false for duplicate Include, got:\n%s", expDup.String())
	}
	if expDup.Conjunctions[0].Predicates[1].Status != oracle.PredicateInvalidConstraint {
		t.Fatalf("expected PredicateInvalidConstraint, got %+v", expDup.Conjunctions[0].Predicates[1])
	}

	// 2. Out-of-range DocID
	badIDDoc := be_indexer.NewDocument(core.MaxDocID + 1).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj"),
	)
	expBadID, err := be_indexer.ExplainDocument(schema, badIDDoc, q)
	if err != nil {
		t.Fatalf("ExplainDocument badID: %v", err)
	}
	if expBadID.Valid || expBadID.Matched || expBadID.BuildErr == nil {
		t.Fatalf("expected Valid=false Matched=false for out-of-range DocID, got:\n%s", expBadID.String())
	}

	// 3. nil Conjunction
	nilConjDoc := &be_indexer.Document{
		ID:   3,
		Cons: []*be_indexer.Conjunction{nil, be_indexer.NewConjunction().In("city", "bj")},
	}
	expNilConj, err := be_indexer.ExplainDocument(schema, nilConjDoc, q)
	if err != nil {
		t.Fatalf("ExplainDocument nilConj: %v", err)
	}
	if expNilConj.Valid || expNilConj.Matched || expNilConj.BuildErr == nil {
		t.Fatalf("expected Valid=false Matched=false for nil Conjunction, got:\n%s", expNilConj.String())
	}
}

func TestExplainDocument_BuiltInGeoParity(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"loc":  {IndexType: be_indexer.IndexNameDefault, Encoder: geo.EncoderName},
	}
	bj := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}
	docMatch := be_indexer.NewDocument(1).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj").In("loc", bj),
	)
	docVeto := be_indexer.NewDocument(2).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj").NotIn("loc", bj),
	)

	for _, tc := range []struct {
		name    string
		doc     *be_indexer.Document
		assigns be_indexer.Assignments
		wantHit bool
		wantSub string
	}{
		{
			name:    "include_hit",
			doc:     docMatch,
			assigns: be_indexer.Assignments{"city": "bj", "loc": geo.GeoQuery{Lat: 39.905, Lng: 116.408}},
			wantHit: true,
			wantSub: "matched cell(s)",
		},
		{
			name:    "include_miss",
			doc:     docMatch,
			assigns: be_indexer.Assignments{"city": "bj", "loc": geo.GeoQuery{Lat: 31.2304, Lng: 121.4737}},
			wantHit: false,
			wantSub: "no geohash intersection",
		},
		{
			name:    "exclude_veto",
			doc:     docVeto,
			assigns: be_indexer.Assignments{"city": "bj", "loc": geo.GeoQuery{Lat: 39.905, Lng: 116.408}},
			wantHit: false,
			wantSub: "vetoed by cell(s)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realHit, bErr, qErr := evalRealEngine(t, schema, tc.doc, tc.assigns, be_indexer.BuildSegmentOptions{})
			if bErr != nil || qErr != nil || realHit != tc.wantHit {
				t.Fatalf("real engine mismatch: hit=%v want=%v bErr=%v qErr=%v", realHit, tc.wantHit, bErr, qErr)
			}
			exp, err := be_indexer.ExplainDocument(schema, tc.doc, tc.assigns)
			if err != nil {
				t.Fatal(err)
			}
			if !exp.Valid || exp.Matched != tc.wantHit {
				t.Fatalf("explain mismatch: got=%v want=%v\n%s", exp.Matched, tc.wantHit, exp.String())
			}
			if !strings.Contains(exp.String(), tc.wantSub) {
				t.Fatalf("expected detail substring %q in:\n%s", tc.wantSub, exp.String())
			}
		})
	}
}

type exactWrapEncoder struct {
	inner parser.PredicateEncoder
	miss  string
	hit   string
}

func (e exactWrapEncoder) EncodeConstraint(expr *core.Constraint) ([]parser.EncodedRecord, error) {
	return e.inner.EncodeConstraint(expr)
}

func (e exactWrapEncoder) EncodeAssignment(value any) ([]parser.EncodedQuery, error) {
	return e.inner.EncodeAssignment(value)
}

func (e exactWrapEncoder) FormatExplainDetail(_ *core.Constraint, _ any, records []parser.EncodedRecord, _ []parser.EncodedQuery, matchedDetails []string) string {
	if len(matchedDetails) > 0 {
		return e.hit
	}
	if e.miss != "" {
		return fmt.Sprintf("%s (candidates=%d)", e.miss, len(records))
	}
	return ""
}

func TestExplainDocument_CustomExplainDetailFormatter(t *testing.T) {
	baseEnc, err := parser.NewPredicateEncoder("f", core.FieldOption{IndexType: be_indexer.IndexNameDefault})
	if err != nil {
		t.Fatal(err)
	}
	const encCustom = "test_explain_detail_fmt"
	const encEmptyHit = "test_explain_detail_empty_hit"
	parser.RegisterPredicateEncoder(encCustom, func(core.FieldName, core.FieldOption) (parser.PredicateEncoder, error) {
		return exactWrapEncoder{inner: baseEnc, hit: "custom-hit-banner", miss: "custom-miss-banner"}, nil
	})
	parser.RegisterPredicateEncoder(encEmptyHit, func(core.FieldName, core.FieldOption) (parser.PredicateEncoder, error) {
		return exactWrapEncoder{inner: baseEnc, hit: "", miss: "custom-miss-only"}, nil
	})

	schema := be_indexer.Schema{
		"a": {IndexType: be_indexer.IndexNameDefault, Encoder: encCustom},
		"b": {IndexType: be_indexer.IndexNameDefault, Encoder: encEmptyHit},
	}
	doc := be_indexer.NewDocument(1).AddConjunction(
		be_indexer.NewConjunction().In("a", "x").In("b", "y"),
	)

	expHit, err := be_indexer.ExplainDocument(schema, doc, be_indexer.Assignments{"a": "x", "b": "y"})
	if err != nil {
		t.Fatal(err)
	}
	if !expHit.Valid || !expHit.Matched {
		t.Fatalf("expected hit, got:\n%s", expHit.String())
	}
	peA := expHit.Conjunctions[0].Predicates[0]
	if peA.Detail != "custom-hit-banner" || len(peA.MatchedDetails) != 1 || peA.MatchedDetails[0] != `matched term "x"` {
		t.Fatalf("custom Detail should not alter MatchedDetails: %+v", peA)
	}
	peB := expHit.Conjunctions[0].Predicates[1]
	if peB.Detail != `matched term "y"` {
		t.Fatalf("empty hit formatter return should keep default detail, got %q", peB.Detail)
	}

	expMiss, err := be_indexer.ExplainDocument(schema, doc, be_indexer.Assignments{"a": "z", "b": "z"})
	if err != nil {
		t.Fatal(err)
	}
	if !expMiss.Valid || expMiss.Matched {
		t.Fatalf("expected miss, got:\n%s", expMiss.String())
	}
	if got := expMiss.Conjunctions[0].Predicates[0].Detail; got != "custom-miss-banner (candidates=1)" {
		t.Fatalf("unexpected custom miss detail: %q", got)
	}
	if got := expMiss.Conjunctions[0].Predicates[1].Detail; got != "custom-miss-only (candidates=1)" {
		t.Fatalf("unexpected custom miss-only detail: %q", got)
	}
}

func TestExplainDocument_UnreferencedSchemaFieldQueryErrorParity(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"age":  {IndexType: be_indexer.IndexNameDefault, Encoder: "number"},
	}
	// doc does NOT mention "age", only "city".
	doc := be_indexer.NewDocument(7).AddConjunction(
		be_indexer.NewConjunction().In("city", "bj"),
	)
	assigns := be_indexer.Assignments{"city": "bj", "age": "not-an-int"}

	// Default (fail-fast): both real engine and ExplainDocument fail even when "age" is unreferenced by doc.
	_, _, realDefaultErr := evalRealEngine(t, schema, doc, assigns, be_indexer.BuildSegmentOptions{})
	if realDefaultErr == nil {
		t.Fatal("expected default real engine error on unreferenced bad schema field")
	}
	if _, err := be_indexer.ExplainDocument(schema, doc, assigns); err == nil {
		t.Fatal("expected default ExplainDocument error on unreferenced bad schema field")
	}

	// Opt-in SkipInvalidFields: both skip "age" and match doc.
	realHit, bErr, qErr := evalRealEngine(t, schema, doc, assigns, be_indexer.BuildSegmentOptions{}, be_indexer.WithSkipInvalidFields())
	if bErr != nil || qErr != nil || !realHit {
		t.Fatalf("SkipInvalidFields real engine expected hit, got hit=%v bErr=%v qErr=%v", realHit, bErr, qErr)
	}
	expSkip, err := be_indexer.ExplainDocument(schema, doc, assigns, be_indexer.WithExplainSkipInvalidFields(true))
	if err != nil || !expSkip.Valid || !expSkip.Matched {
		t.Fatalf("SkipInvalidFields ExplainDocument expected match, got err=%v exp=\n%s", err, expSkip.String())
	}
}

type kindOverrideBW struct {
	kind string
	bw   segment.BlockWriter
}

func (w kindOverrideBW) WriteBlock(k string, data []byte) error {
	if k == segment.BlockKindDict {
		k = w.kind
	}
	return w.bw.WriteBlock(k, data)
}

type kindDictBuilder struct {
	kind  string
	inner segment.IndexBuilder
}

func (b *kindDictBuilder) AddRecord(record any, entries []core.EntryID) error {
	return b.inner.AddRecord(record, entries)
}

func (b *kindDictBuilder) Build(bw segment.BlockWriter) error {
	return b.inner.Build(kindOverrideBW{kind: b.kind, bw: bw})
}

func TestExplainDocument_ContainerMatchErrorAlwaysFails(t *testing.T) {
	const kind = "test_match_err_always_fails_container"
	if !segment.HasIndex(kind) {
		segment.RegisterIndex(kind, segment.IndexDef{
			Builder: func(env segment.BuilderEnv) segment.IndexBuilder {
				return &kindDictBuilder{kind: kind, inner: segment.NewDictBuilder(env)}
			},
			Reader: func(b []byte) (segment.IndexReader, error) {
				d, err := segment.NewFlatDict(b)
				if err != nil {
					return nil, err
				}
				return &partialDictReader{dict: d}, nil
			},
			Match: func(record any, query core.QueryKey) (bool, string, error) {
				if query.Kind != core.QueryKeyString {
					return false, "", fmt.Errorf("match_err: expected string key")
				}
				if query.Str == "__bad_key__" {
					return false, "", fmt.Errorf("match_err: simulated key error")
				}
				return segment.ExactTermMatcher(record, query)
			},
		})
	}
	schema := be_indexer.Schema{"f": {IndexType: kind, Encoder: "default"}}
	doc := be_indexer.NewDocument(1).AddConjunction(be_indexer.NewConjunction().In("f", "ok"))

	// Both mixed keys and solo bad key must fail fast in engine AND ExplainDocument,
	// even when SkipInvalidFields is enabled (container Match errors are never skipped).
	for _, assigns := range []be_indexer.Assignments{
		{"f": []string{"__bad_key__", "ok"}},
		{"f": "__bad_key__"},
	} {
		for _, skip := range []bool{false, true} {
			var qOpts []be_indexer.QueryOption
			var eOpts []be_indexer.ExplainOption
			if skip {
				qOpts = append(qOpts, be_indexer.WithSkipInvalidFields())
				eOpts = append(eOpts, be_indexer.WithExplainSkipInvalidFields(true))
			}
			if _, _, err := evalRealEngine(t, schema, doc, assigns, be_indexer.BuildSegmentOptions{}, qOpts...); err == nil {
				t.Fatalf("engine(%v, skip=%v) must fail on container MatchQuery error", assigns, skip)
			}
			if _, err := be_indexer.ExplainDocument(schema, doc, assigns, eOpts...); err == nil {
				t.Fatalf("ExplainDocument(%v, skip=%v) must fail on container MatchRecord error", assigns, skip)
			}
		}
	}
}

type partialDictReader struct {
	dict *segment.FlatDict
}

func (p *partialDictReader) MatchQuery(ctx *segment.BlockContext, field core.FieldName, query core.QueryKey) error {
	if query.Kind == core.QueryKeyString && query.Str == "__bad_key__" {
		return fmt.Errorf("partial_fail: simulated key error")
	}
	return segment.NewDictReader(p.dict).MatchQuery(ctx, field, query)
}
