package be_indexer_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	be "github.com/echoface/be_indexer/v2"
	_ "github.com/echoface/be_indexer/v2/container/fst"
	_ "github.com/echoface/be_indexer/v2/container/mph"
	"github.com/echoface/be_indexer/v2/expr"
)

func TestP0_BlockNameCollisionsAndWildcardsUnderscore(t *testing.T) {
	schema := be.Schema{
		"tag":     {IndexType: "mph_dict"},
		"tag_mph": {IndexType: be.IndexNameDefault},
		"url":     {IndexType: "fst_dict"},
		"url_fst": {IndexType: be.IndexNameDefault},
		"_":       {IndexType: be.IndexNameDefault},
	}

	docs := []*be.Document{
		be.NewDocument(1).AddConjunction(
			be.NewConjunction().
				Include("tag", "vip").
				Include("url", "/home").
				Include("_", "w1"),
		),
		be.NewDocument(2).AddConjunction(
			be.NewConjunction().
				Include("tag_mph", "vip_alt").
				Include("url_fst", "/alt"),
		),
		be.NewDocument(3).AddConjunction(
			be.NewConjunction().
				Include("tag_mph", "ok").
				Exclude("tag", "banned"),
		),
		// K=0 wildcard doc must coexist safely with "_" field.
		be.NewDocument(4).AddConjunction(
			be.NewConjunction().Exclude("tag", "banned"),
		),
	}

	var buf bytes.Buffer
	if err := be.BuildSegment(&buf, schema, docs, be.BuildSegmentOptions{}); err != nil {
		t.Fatalf("BuildSegment failed: %v", err)
	}
	sr, err := be.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewSegmentReader failed: %v", err)
	}
	eng, err := be.NewEngine(schema, []*be.SegmentReader{sr})
	if err != nil {
		_ = sr.Close()
		t.Fatalf("NewEngine failed: %v", err)
	}
	defer eng.Close()

	// tag="vip" must not be overwritten by tag_mph!
	res, err := eng.Retrieve(be.Assignments{"tag": "vip", "url": "/home", "_": "w1"})
	if err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}
	if !res.Contains(1) || !res.Contains(4) || res.Cardinality() != 2 {
		t.Fatalf("unexpected match for doc 1 & wildcard doc 4: %v", bitmapToSortedSlice(res))
	}

	// Exclude on "tag" must NOT be dropped by colliding with "tag_mph"!
	res, err = eng.Retrieve(be.Assignments{"tag_mph": "ok", "tag": "banned"})
	if err != nil {
		t.Fatalf("Retrieve veto failed: %v", err)
	}
	if res.Contains(3) || res.Contains(4) || res.Cardinality() != 0 {
		t.Fatalf("expected banned veto for docs 3 and 4, got %v", bitmapToSortedSlice(res))
	}

	// Matching doc 2 via tag_mph + url_fst still hits doc 2 + wildcard 4.
	res, err = eng.Retrieve(be.Assignments{"tag_mph": "vip_alt", "url_fst": "/alt"})
	if err != nil {
		t.Fatalf("Retrieve alt failed: %v", err)
	}
	if !res.Contains(2) || !res.Contains(4) || res.Cardinality() != 2 {
		t.Fatalf("unexpected match for doc 2 + wildcard 4: %v", bitmapToSortedSlice(res))
	}
}

func TestP0_EngineCloseReturnsErrEngineClosed(t *testing.T) {
	schema := be.Schema{"city": {IndexType: be.IndexNameDefault}}
	docs := []*be.Document{be.NewDocument(1).AddConjunction(be.NewConjunction().Include("city", "bj"))}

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
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Retrieve(be.Assignments{"city": "bj"}); !errors.Is(err, be.ErrEngineClosed) {
		t.Fatalf("Retrieve after Close: got %v, want ErrEngineClosed", err)
	}
	if err := eng.RetrieveWithCollector(be.Assignments{"city": "bj"}, be.NewDocIDCollector()); !errors.Is(err, be.ErrEngineClosed) {
		t.Fatalf("RetrieveWithCollector after Close: got %v, want ErrEngineClosed", err)
	}
	if _, err := eng.RetrieveTopK(be.Assignments{"city": "bj"}, 5, nil); !errors.Is(err, be.ErrEngineClosed) {
		t.Fatalf("RetrieveTopK after Close: got %v, want ErrEngineClosed", err)
	}
}

func TestP0_SnowflakeBigIntPrecisionEndToEnd(t *testing.T) {
	schema := be.Schema{
		"uid": {IndexType: be.IndexNameDefault, Encoder: "number"},
		"rid": {IndexType: be.IndexNameExtendRange, Encoder: be.IndexNameExtendRange},
	}
	idA := int64(9007199254740993) // 2^53 + 1
	idB := int64(9007199254740992) // 2^53

	docs := []*be.Document{
		be.NewDocument(1).AddConjunction(be.NewConjunction().Include("uid", idA).Between("rid", idA, idA)),
		be.NewDocument(2).AddConjunction(be.NewConjunction().Include("uid", idB).Between("rid", idB, idB)),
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

	// Exact int64 / json.Number / string lookup distinguishes 2^53+1 from 2^53.
	for _, q := range []be.Assignments{
		{"uid": idA, "rid": idA},
		{"uid": json.Number("9007199254740993"), "rid": "9007199254740993.0"},
	} {
		res, err := eng.Retrieve(q)
		if err != nil {
			t.Fatalf("Retrieve(%v) failed: %v", q, err)
		}
		if got := bitmapToSortedSlice(res); len(got) != 1 || got[0] != 1 {
			t.Fatalf("Retrieve(%v) = %v, want [1]", q, got)
		}
	}

	// Imprecise float64 >= 2^53 must error by default & at build rather than silently rounding.
	if _, err := eng.Retrieve(be.Assignments{"uid": float64(idA), "rid": idA}); err == nil {
		t.Fatal("expected error for imprecise float64 > 2^53")
	}
	badDoc := be.NewDocument(3).AddConjunction(be.NewConjunction().Include("uid", float64(idB)))
	var badBuf bytes.Buffer
	if err := be.BuildSegment(&badBuf, schema, []*be.Document{badDoc}, be.BuildSegmentOptions{}); err == nil {
		t.Fatal("expected build error for float64(2^53)")
	}
	// Extreme int64 near MaxInt64 via string/json.Number also exact.
	extremeDoc := be.NewDocument(4).AddConjunction(be.NewConjunction().Include("uid", json.Number("9223372036854775807.0")))
	badBuf.Reset()
	if err := be.BuildSegment(&badBuf, schema, []*be.Document{extremeDoc}, be.BuildSegmentOptions{}); err != nil {
		t.Fatalf("expected MaxInt64 decimal string to succeed, got %v", err)
	}
	_ = math.MaxInt64
}

func TestP0_EmptyConstraintsRejectedAndExactEmptyTermPreserved(t *testing.T) {
	schema := be.Schema{
		"city": {IndexType: be.IndexNameDefault},
		"kw":   {IndexType: be.IndexNameACMatcher, Encoder: be.IndexNameACMatcher},
		"age":  {IndexType: be.IndexNameExtendRange, Encoder: be.IndexNameExtendRange},
	}

	badDocs := []struct {
		name string
		doc  *be.Document
	}{
		{"empty_include_slice", be.NewDocument(1).AddConjunction(be.NewConjunction().Include("city", []string{}))},
		{"empty_exclude_slice", be.NewDocument(2).AddConjunction(be.NewConjunction().Exclude("city", []string{}))},
		{"nil_include", be.NewDocument(3).AddConjunction(be.NewConjunction().Include("city", nil))},
		{"nil_exclude", be.NewDocument(4).AddConjunction(be.NewConjunction().Exclude("city", nil))},
		{"ac_empty_include", be.NewDocument(5).AddConjunction(be.NewConjunction().Include("kw", ""))},
		{"ac_empty_exclude", be.NewDocument(6).AddConjunction(be.NewConjunction().Exclude("kw", ""))},
		{"range_empty_eq", be.NewDocument(7).AddConjunction(be.NewConjunction().Include("age", []int{}))},
		{"range_gt_max", be.NewDocument(8).AddConjunction(be.NewConjunction().GreaterThan("age", math.MaxInt64))},
	}

	for _, tc := range badDocs {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := be.BuildSegment(&buf, schema, []*be.Document{tc.doc}, be.BuildSegmentOptions{})
			if !errors.Is(err, be.ErrEmptyConstraint) {
				t.Fatalf("%s: BuildSegment err=%v, want ErrEmptyConstraint", tc.name, err)
			}
			exp, err := be.ExplainDocument(schema, tc.doc, be.Assignments{"city": "bj", "kw": "hello", "age": 10})
			if err != nil {
				t.Fatalf("%s: ExplainDocument err=%v", tc.name, err)
			}
			if exp.Valid || exp.Matched || exp.BuildErr == nil {
				t.Fatalf("%s: ExplainDocument expected invalid & unmatched, got:\n%s", tc.name, exp.String())
			}
		})
	}

	// expr.Compile must reject empty value sets with ErrEmptyConstraint.
	for _, ast := range []expr.Expr{
		expr.In("city", []string{}),
		expr.NotIn("city", []string{}),
		expr.Eq("city", nil),
	} {
		if _, err := expr.Compile(1, ast, expr.CompileOptions{}); !errors.Is(err, be.ErrEmptyConstraint) {
			t.Fatalf("expr.Compile expected ErrEmptyConstraint, got %v", err)
		}
	}

	// Exact-term empty string "" on default container IS a valid 1-term constraint.
	goodEmptyStr := be.NewDocument(10).AddConjunction(be.NewConjunction().Include("city", ""))
	var buf bytes.Buffer
	if err := be.BuildSegment(&buf, schema, []*be.Document{goodEmptyStr}, be.BuildSegmentOptions{}); err != nil {
		t.Fatalf("exact-term empty string build failed: %v", err)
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
	res, err := eng.Retrieve(be.Assignments{"city": ""})
	if err != nil || !res.Contains(10) || res.Cardinality() != 1 {
		t.Fatalf("exact-term empty string retrieval failed: res=%v err=%v", bitmapToSortedSlice(res), err)
	}
}

func TestP0_PublishRollbackCollectGarbageAndHolderEndToEnd(t *testing.T) {
	root := t.TempDir()
	schema := be.Schema{"city": {IndexType: be.IndexNameDefault}}

	// Build and publish Full gen 1.
	fb, err := be.NewFullIndexBuilder(be.FullIndexBuildOptions{
		Root: root, Generation: 1, SnapshotWatermark: 100, Fields: schema,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if err := fb.AddDocument(be.NewDocument(1).AddConjunction(be.NewConjunction().Include("city", "bj"))); err != nil {
		t.Fatal(err)
	}
	fullDesc, err := fb.Build()
	if err != nil {
		t.Fatal(err)
	}
	m1, err := be.Publish(root, be.PublishRequest{
		IndexName: "e2e", Generation: 1, Fields: schema, Full: fullDesc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m1.CreatedAtUnix == 0 {
		t.Fatal("expected CreatedAtUnix populated on Publish")
	}

	holder, err := be.NewIndexHolder(root, schema, be.LoaderOptions{SegmentLoad: be.SegmentLoadMmapVerify})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if holder.Generation() != 1 || holder.Manifest().Stats().FullDocCount != 1 {
		t.Fatalf("unexpected gen1 holder state: gen=%d stats=%+v", holder.Generation(), holder.Manifest().Stats())
	}

	// Build and publish Delta gen 2 updating doc 1 from "bj" -> "sh".
	db, err := be.NewDeltaIndexBuilder(be.DeltaIndexBuildOptions{
		Root: root, Generation: 2, FromWatermarkExclusive: 100, ToWatermarkInclusive: 200, Fields: schema,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.AddMutation(be.Mutation{
		Op: be.MutationUpsert, DocID: 1, Version: 1,
		Document: be.NewDocument(1).AddConjunction(be.NewConjunction().Include("city", "sh")),
	}); err != nil {
		t.Fatal(err)
	}
	deltaDesc, err := db.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.Publish(root, be.PublishRequest{
		IndexName: "e2e", Generation: 2, Fields: schema, Full: fullDesc, Deltas: []be.DeltaIndexDescriptor{deltaDesc},
	}); err != nil {
		t.Fatal(err)
	}
	if err := holder.Reload(); err != nil {
		t.Fatal(err)
	}
	if holder.Generation() != 2 || holder.Manifest().Stats().DeltaDocCount != 1 {
		t.Fatalf("unexpected gen2 holder state: gen=%d stats=%+v", holder.Generation(), holder.Manifest().Stats())
	}
	res, err := holder.Retrieve(be.Assignments{"city": "sh"})
	if err != nil || !res.Contains(1) {
		t.Fatalf("expected gen2 to match sh: res=%v err=%v", bitmapToSortedSlice(res), err)
	}

	// Rollback to gen 1 cleanly restores city="bj".
	if _, err := be.Rollback(root, 1); err != nil {
		t.Fatalf("Rollback(1) failed: %v", err)
	}
	if err := holder.Reload(); err != nil {
		t.Fatal(err)
	}
	if holder.Generation() != 1 {
		t.Fatalf("expected gen 1 after rollback, got %d", holder.Generation())
	}
	res, err = holder.Retrieve(be.Assignments{"city": "bj"})
	if err != nil || !res.Contains(1) {
		t.Fatalf("expected gen1 rollback to match bj: res=%v err=%v", bitmapToSortedSlice(res), err)
	}

	// CollectGarbage runs cleanly with KeepManifests=2 retaining gen 1 and gen 2.
	rep, err := be.CollectGarbage(root, be.GCOptions{KeepManifests: 2, MinAge: time.Hour})
	if err != nil {
		t.Fatalf("CollectGarbage failed: %v", err)
	}
	if len(rep.RemovedManifests) != 0 {
		t.Fatalf("unexpected removals: %+v", rep)
	}
}
