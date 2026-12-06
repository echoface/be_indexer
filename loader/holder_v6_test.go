package loader_test

import (
	"context"
	"errors"
	"testing"

	"github.com/echoface/be_indexer/builder"
	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/loader"
	"github.com/echoface/be_indexer/manifest"
)

func TestHolderReusesUnchangedFullOnDeltaReload(t *testing.T) {
	root := t.TempDir()
	schema := core.Schema{
		"city": {IndexType: core.IndexNameDefault},
		"age":  {IndexType: core.IndexNameExtendRange, Encoder: core.IndexNameExtendRange},
	}

	// Build full generation 1.
	fb, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            schema,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if err := fb.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("city", "bj").Between("age", 18, 30))); err != nil {
		t.Fatal(err)
	}
	if err := fb.AddDocument(core.NewDocument(2).AddConjunction(core.NewConjunction().In("city", "sh").Between("age", 20, 40))); err != nil {
		t.Fatal(err)
	}
	fullDesc, err := fb.Build()
	if err != nil {
		t.Fatal(err)
	}

	m1, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "reuse-test",
		Generation: 1,
		Fields:     schema,
		Full:       fullDesc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m1); err != nil {
		t.Fatal(err)
	}

	h, err := loader.NewHolder(root, schema, loader.Options{SegmentLoad: loader.SegmentLoadMmapVerify})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if h.FullLoadCount() != 1 || h.FullReuseCount() != 0 {
		t.Fatalf("after initial load: loads=%d reuses=%d", h.FullLoadCount(), h.FullReuseCount())
	}
	fullPtr1 := h.UnsafeCurrent().Snapshot().FullEngine

	// Build delta generation 2 referencing the SAME full generation 1.
	db, err := builder.NewDeltaIndexBuilder(builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 100,
		ToWatermarkInclusive:   110,
		Fields:                 schema,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.AddMutation(builder.Mutation{
		DocID:   2,
		Version: 2,
		Op:      builder.MutationUpsert,
		Document: core.NewDocument(2).AddConjunction(
			core.NewConjunction().In("city", "bj").GreaterOrEqual("age", 20),
		),
	}); err != nil {
		t.Fatal(err)
	}
	deltaDesc, err := db.Build()
	if err != nil {
		t.Fatal(err)
	}

	m2, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "reuse-test",
		Generation: 2,
		Fields:     schema,
		Full:       fullDesc,
		Deltas:     []manifest.DeltaIndexDescriptor{deltaDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000002.json", m2); err != nil {
		t.Fatal(err)
	}

	if err := h.Reload(); err != nil {
		t.Fatal(err)
	}
	if h.FullLoadCount() != 1 || h.FullReuseCount() != 1 {
		t.Fatalf("delta reload must reuse unchanged full: loads=%d reuses=%d", h.FullLoadCount(), h.FullReuseCount())
	}
	if h.UnsafeCurrent().Snapshot().FullEngine != fullPtr1 {
		t.Fatalf("expected identical FullEngine pointer after delta-only reload")
	}

	res, err := h.Retrieve(core.Assignments{"city": "bj", "age": 25})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Contains(1) || !res.Contains(2) || res.Cardinality() != 2 {
		t.Fatalf("expected docs {1, 2}, got cardinality=%d", res.Cardinality())
	}

	// Verify ReloadContext respects cancelled context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.ReloadContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestAdditiveSchemaEvolutionAcrossFullAndHolder(t *testing.T) {
	root := t.TempDir()
	oldSchema := core.Schema{
		"city": {IndexType: core.IndexNameDefault},
	}
	newSchema := core.Schema{
		"city":   {IndexType: core.IndexNameDefault},
		"gender": {IndexType: core.IndexNameDefault},
		"age":    {IndexType: core.IndexNameExtendRange, Encoder: core.IndexNameExtendRange},
	}

	fb, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 10,
		Fields:            oldSchema,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if err := fb.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("city", "bj"))); err != nil {
		t.Fatal(err)
	}
	fullDesc, err := fb.Build()
	if err != nil {
		t.Fatal(err)
	}
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "schema-evo",
		Generation: 1,
		Fields:     oldSchema,
		Full:       fullDesc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatal(err)
	}

	// Superset schema opens older artifact cleanly!
	h, err := loader.NewHolder(root, newSchema, loader.Options{SegmentLoad: loader.SegmentLoadMmapVerify})
	if err != nil {
		t.Fatalf("superset schema should load old artifact: %v", err)
	}
	defer h.Close()

	res, err := h.Retrieve(core.Assignments{"city": "bj", "gender": "M", "age": 25})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Contains(1) || res.Cardinality() != 1 {
		t.Fatalf("expected doc 1, got card=%d", res.Cardinality())
	}

	// Incompatible schema (changed IndexType) must still be rejected.
	badSchema := core.Schema{
		"city": {IndexType: core.IndexNameACMatcher, Encoder: core.IndexNameACMatcher},
	}
	if _, err := loader.OpenIndex(root, badSchema, loader.Options{}); err == nil {
		t.Fatalf("expected error when IndexType changes")
	}
}
