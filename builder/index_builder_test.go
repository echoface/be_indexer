package builder_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/echoface/be_indexer/builder"
	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/loader"
	"github.com/echoface/be_indexer/manifest"
)

func artifactFields() core.Schema {
	return core.Schema{
		"a": {Encoder: "number"},
	}
}

func assertArtifactIDs(t *testing.T, got *core.BitmapDocSet, want ...core.DocID) {
	t.Helper()
	gotSlice := bitmapToSlice(got)
	if len(gotSlice) != len(want) {
		t.Fatalf("ids length mismatch: got=%v want=%v", gotSlice, want)
	}
	for i := range want {
		if gotSlice[i] != want[i] {
			t.Fatalf("ids mismatch: got=%v want=%v", gotSlice, want)
		}
	}
}

func bitmapToSlice(b *core.BitmapDocSet) core.DocIDList {
	var ids core.DocIDList
	b.ForEach(func(id core.DocID) { ids = append(ids, id) })
	return ids
}

// buildFull is a small helper that pushes docs into a FullIndexBuilder and
// commits, mirroring the common call pattern.
func buildFull(t *testing.T, opt builder.FullIndexBuildOption, docs []*core.Document) manifest.FullIndexDescriptor {
	t.Helper()
	b, err := builder.NewFullIndexBuilder(opt)
	if err != nil {
		t.Fatalf("NewFullIndexBuilder failed: %v", err)
	}
	defer b.Close()
	for _, doc := range docs {
		if err := b.AddDocument(doc); err != nil {
			t.Fatalf("AddDocument failed: %v", err)
		}
	}
	full, err := b.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	return full
}

func buildDelta(t *testing.T, opt builder.DeltaIndexBuildOption, mutations []builder.Mutation) manifest.DeltaIndexDescriptor {
	t.Helper()
	b, err := builder.NewDeltaIndexBuilder(opt)
	if err != nil {
		t.Fatalf("NewDeltaIndexBuilder failed: %v", err)
	}
	defer b.Close()
	for _, m := range mutations {
		if err := b.AddMutation(m); err != nil {
			t.Fatalf("AddMutation failed: %v", err)
		}
	}
	delta, err := b.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	return delta
}

func TestFullIndexBuilderWritesSegmentsAndDescriptors(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{MaxDocsPerSegment: 1},
	}, []*core.Document{
		core.NewDocument(10).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(20).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	if full.Path != "full/full-000001" {
		t.Fatalf("full path mismatch: %s", full.Path)
	}
	if len(full.Segments) != 2 {
		t.Fatalf("expected 2 segments, got %d", len(full.Segments))
	}
	for _, seg := range full.Segments {
		data, err := os.ReadFile(filepath.Join(root, full.Path, seg.File))
		if err != nil {
			t.Fatal(err)
		}
		// Descriptor is self-describing & verifiable (size + sha256).
		if seg.Size != uint64(len(data)) || seg.Checksum != manifest.SHA256Checksum(data) {
			t.Fatalf("segment descriptor mismatch: %#v", seg)
		}
		if seg.DocCount != 1 || seg.MinDocID == 0 || seg.MaxDocID == 0 {
			t.Fatalf("segment doc stats mismatch: %#v", seg)
		}
	}
	// tmp dir must be consumed by rename (no residue under root/tmp).
	if matches, _ := filepath.Glob(filepath.Join(root, "tmp", "*")); len(matches) != 0 {
		t.Fatalf("expected tmp cleaned, got %v", matches)
	}
	// run/wildcard-run scratch dirs must be cleaned inside the published dir.
	if matches, _ := filepath.Glob(filepath.Join(root, full.Path, ".runs", "*")); len(matches) != 0 {
		t.Fatalf("expected run files cleaned, got %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(root, full.Path, ".wildcard-runs", "*")); len(matches) != 0 {
		t.Fatalf("expected wildcard run files cleaned, got %v", matches)
	}
}

func TestBuildArtifactThenOpenIndexEndToEnd(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{},
	}, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 3)),
	})
	delta := buildDelta(t, builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 100,
		ToWatermarkInclusive:   110,
		Fields:                 fields,
		Options:                builder.BuildDirectoryOptions{},
	}, []builder.Mutation{
		{DocID: 1, Version: 1, Op: builder.MutationUpsert, Document: core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 2))},
		{DocID: 2, Version: 1, Op: builder.MutationDelete},
		{DocID: 3, Version: 1, Op: builder.MutationDelete},
		{DocID: 3, Version: 2, Op: builder.MutationUpsert, Document: core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 4))},
	})
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "ad-targeting-test",
		Generation: 2,
		Fields:     fields,
		Full:       full,
		Deltas:     []manifest.DeltaIndexDescriptor{delta},
	})
	if err != nil {
		t.Fatalf("NewSnapshotManifest failed: %v", err)
	}
	if err := manifest.PublishManifest(root, "manifest-000002.json", m); err != nil {
		t.Fatalf("PublishManifest failed: %v", err)
	}
	ce, err := loader.OpenIndex(root, fields, loader.Options{})
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	ids, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids)
	ids, err = ce.Retrieve(core.Assignments{"a": 2})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 1)
	ids, err = ce.Retrieve(core.Assignments{"a": 4})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 3)
}

func TestFullIndexBuilderStreamingMultiSegmentEndToEnd(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{MaxDocsPerSegment: 2, MaxSpillBufferBytes: 64},
	}, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	if len(full.Segments) != 2 {
		t.Fatalf("expected 2 streaming segments, got %d", len(full.Segments))
	}
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "stream-full-test",
		Generation: 1,
		Fields:     fields,
		Full:       full,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatal(err)
	}
	ce, err := loader.OpenIndex(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 1, 2)
	ids, err = ce.Retrieve(core.Assignments{"a": 2})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 3)
}

func TestFullIndexBuilderV5EmbedsWildcards(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{MaxDocsPerSegment: 1},
	}, []*core.Document{
		core.NewDocument(100).AddConjunction(core.NewConjunction().NotIn("a", 99)),
		core.NewDocument(1).AddConjunction(core.NewConjunction().NotIn("a", 99)),
	})
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "segment-v5-test",
		Generation: 1,
		Fields:     fields,
		Full:       full,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatal(err)
	}
	ce, err := loader.OpenIndex(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := ce.Retrieve(core.Assignments{})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 1, 100)
	ids, err = ce.Retrieve(core.Assignments{"a": 99})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids)
}

func TestDeltaIndexBuilderDeleteOnly(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 10,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{},
	}, []*core.Document{core.NewDocument(9).AddConjunction(core.NewConjunction().In("a", 1))})

	delta := buildDelta(t, builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 10,
		ToWatermarkInclusive:   11,
		Fields:                 fields,
	}, []builder.Mutation{{DocID: 9, Version: 1, Op: builder.MutationDelete}})

	if len(delta.Segments) != 0 {
		t.Fatalf("delete-only delta should not write segments: %#v", delta.Segments)
	}
	if delta.ChangedDocCount != 1 || delta.DeletedDocCount != 1 {
		t.Fatalf("delta change counts mismatch: changed=%d deleted=%d", delta.ChangedDocCount, delta.DeletedDocCount)
	}
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "delete-only-test",
		Generation: 2,
		Fields:     fields,
		Full:       full,
		Deltas:     []manifest.DeltaIndexDescriptor{delta},
	})
	if err != nil {
		t.Fatalf("NewSnapshotManifest failed: %v", err)
	}
	if err := manifest.PublishManifest(root, "manifest-000002.json", m); err != nil {
		t.Fatal(err)
	}
	ce, err := loader.OpenIndex(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids)
}

func TestNewFullIndexBuilderRejectsExistingGeneration(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	finalDir := filepath.Join(root, "full", "full-000001")
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(finalDir, "marker")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 1,
		Fields:            fields,
	})
	if !errors.Is(err, builder.ErrGenerationExists) {
		t.Fatalf("expected ErrGenerationExists, got %v", err)
	}
	data, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != "keep" {
		t.Fatalf("existing directory was modified: %q", data)
	}
}

func TestFullIndexBuilderRejectsEmptyDocuments(t *testing.T) {
	b, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              t.TempDir(),
		Generation:        1,
		SnapshotWatermark: 1,
		Fields:            artifactFields(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Build(); err == nil {
		t.Fatal("expected empty full documents error")
	}
}

func TestDeltaIndexBuilderEmptyIsValid(t *testing.T) {
	root := t.TempDir()
	b, err := builder.NewDeltaIndexBuilder(builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 10,
		ToWatermarkInclusive:   11,
		Fields:                 artifactFields(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	delta, err := b.Build()
	if err != nil {
		t.Fatalf("empty delta should be valid: %v", err)
	}
	if delta.ChangedDocCount != 0 || delta.DeletedDocCount != 0 || len(delta.Segments) != 0 {
		t.Fatalf("empty delta descriptor mismatch: %#v", delta)
	}
	if delta.ChangedDocsFile == "" || delta.DeletedDocsFile == "" {
		t.Fatalf("empty delta should still write sidecars: %#v", delta)
	}
}

func TestFullIndexBuilderFailFastPoisonsBuilder(t *testing.T) {
	root := t.TempDir()
	b, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 1,
		Fields:            artifactFields(),
		FailMode:          builder.FailFast,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// A conjunction referencing an unindexed field is fine (skipped); force a
	// real doc-level error via an out-of-range DocID.
	bad := core.NewDocument(1 << 60).AddConjunction(core.NewConjunction().In("a", 1))
	if err := b.AddDocument(bad); err == nil {
		t.Fatal("expected doc-level error under FailFast")
	}
	// Subsequent operations must be rejected.
	if err := b.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))); err == nil {
		t.Fatal("expected poisoned builder to reject AddDocument")
	}
	if _, err := b.Build(); err == nil {
		t.Fatal("expected poisoned builder to reject Build")
	}
	// tmp must be cleaned by the internal fatal path.
	if matches, _ := filepath.Glob(filepath.Join(root, "tmp", "*")); len(matches) != 0 {
		t.Fatalf("expected tmp cleaned after fatal, got %v", matches)
	}
	// final dir must not exist.
	if _, statErr := os.Stat(filepath.Join(root, "full", "full-000001")); !os.IsNotExist(statErr) {
		t.Fatalf("final dir should not exist after failed build")
	}
}

func TestFullIndexBuilderFailSkipContinues(t *testing.T) {
	root := t.TempDir()
	var skippedIDs []core.DocID
	b, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 1,
		Fields:            artifactFields(),
		FailMode:          builder.FailSkip,
		Options:           builder.BuildDirectoryOptions{},
		OnSkip: func(docID core.DocID, err error) {
			skippedIDs = append(skippedIDs, docID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// Good doc, bad doc (out-of-range id), good doc.
	if err := b.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))); err != nil {
		t.Fatal(err)
	}
	if err := b.AddDocument(core.NewDocument(1 << 60).AddConjunction(core.NewConjunction().In("a", 2))); err != nil {
		t.Fatalf("FailSkip should swallow doc error, got %v", err)
	}
	if err := b.AddDocument(core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1))); err != nil {
		t.Fatal(err)
	}
	if b.SkippedCount() != 1 || len(skippedIDs) != 1 {
		t.Fatalf("skip accounting mismatch: count=%d ids=%v", b.SkippedCount(), skippedIDs)
	}
	full, err := b.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "failskip-test",
		Generation: 1,
		Fields:     artifactFields(),
		Full:       full,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatal(err)
	}
	ce, err := loader.OpenIndex(root, artifactFields(), loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Only good docs (1,2) are present; the skipped doc contributed nothing.
	ids, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 1, 2)
}

func TestFullIndexBuilderCloseIdempotentAbortsTmp(t *testing.T) {
	root := t.TempDir()
	b, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 1,
		Fields:            artifactFields(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))); err != nil {
		t.Fatal(err)
	}
	// Abort before Build.
	if err := b.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Second Close is a no-op.
	if err := b.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	// tmp cleaned, no final dir.
	if matches, _ := filepath.Glob(filepath.Join(root, "tmp", "*")); len(matches) != 0 {
		t.Fatalf("expected tmp cleaned after abort, got %v", matches)
	}
	if _, statErr := os.Stat(filepath.Join(root, "full", "full-000001")); !os.IsNotExist(statErr) {
		t.Fatal("final dir should not exist after abort")
	}
	// Add/Build after Close are rejected.
	if err := b.AddDocument(core.NewDocument(2)); !errors.Is(err, builder.ErrBuilderClosed) {
		t.Fatalf("expected ErrBuilderClosed, got %v", err)
	}
}

func TestDeltaIndexBuilderMaxChangedDocsAndCompaction(t *testing.T) {
	root := t.TempDir()
	b, err := builder.NewDeltaIndexBuilder(builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 10,
		ToWatermarkInclusive:   11,
		Fields:                 artifactFields(),
		MaxChangedDocs:         1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// 10,000 updates to the same DocID compact in-place to 1 changed doc and succeed under MaxChangedDocs=1.
	for i := 0; i < 10_000; i++ {
		doc := core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", i+1))
		if err := b.AddMutation(builder.Mutation{DocID: 1, Version: uint64(i + 1), Op: builder.MutationUpsert, Document: doc}); err != nil {
			t.Fatalf("update %d for same DocID failed: %v", i, err)
		}
		if doc.Version != 0 {
			t.Fatalf("AddMutation mutated caller Document.Version: %d", doc.Version)
		}
	}
	// Adding a second unique DocID exceeds MaxChangedDocs=1.
	if err := b.AddMutation(builder.Mutation{DocID: 2, Version: 1, Op: builder.MutationDelete}); !errors.Is(err, builder.ErrTooManyChangedDocs) {
		t.Fatalf("expected ErrTooManyChangedDocs, got %v", err)
	}
}

func TestDeltaIndexBuilderFailSkipAndFailFastAtAddMutation(t *testing.T) {
	fields := core.Schema{
		"a": {Encoder: "number"},
	}

	t.Run("FailFast fails immediately in AddMutation", func(t *testing.T) {
		b, err := builder.NewDeltaIndexBuilder(builder.DeltaIndexBuildOption{
			Root:                   t.TempDir(),
			Generation:             2,
			FromWatermarkExclusive: 1,
			ToWatermarkInclusive:   2,
			Fields:                 fields,
			FailMode:               builder.FailFast,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		badDoc := core.NewDocument(1).AddConjunction(core.NewConjunction().In("unknown", "x"))
		if err := b.AddMutation(builder.Mutation{DocID: 1, Version: 1, Op: builder.MutationUpsert, Document: badDoc}); err == nil {
			t.Fatal("expected FailFast error in AddMutation")
		}
	})

	t.Run("FailSkip skips invalid mutations and preserves prior valid state", func(t *testing.T) {
		root := t.TempDir()
		var skipped []core.DocID
		b, err := builder.NewDeltaIndexBuilder(builder.DeltaIndexBuildOption{
			Root:                   root,
			Generation:             2,
			FromWatermarkExclusive: 10,
			ToWatermarkInclusive:   11,
			Fields:                 fields,
			FailMode:               builder.FailSkip,
			OnSkip:                 func(id core.DocID, _ error) { skipped = append(skipped, id) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		// Valid doc 1 at v1, followed by invalid doc 1 at v2 (must be ignored, keeping v1!).
		if err := b.AddMutation(builder.Mutation{
			DocID: 1, Version: 1, Op: builder.MutationUpsert,
			Document: core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 10)),
		}); err != nil {
			t.Fatal(err)
		}
		if err := b.AddMutation(builder.Mutation{
			DocID: 1, Version: 2, Op: builder.MutationUpsert,
			Document: core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", "not-a-number")),
		}); err != nil {
			t.Fatalf("FailSkip should swallow encode error, got %v", err)
		}
		// Unindexed field on doc 2, empty constraint on doc 3, bad number on doc 4.
		for _, tc := range []builder.Mutation{
			{DocID: 2, Version: 1, Op: builder.MutationUpsert, Document: core.NewDocument(2).AddConjunction(core.NewConjunction().In("unknown", 1))},
			{DocID: 3, Version: 1, Op: builder.MutationUpsert, Document: core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", []int{}))},
		} {
			if err := b.AddMutation(tc); err != nil {
				t.Fatalf("FailSkip should swallow error for doc %d, got %v", tc.DocID, err)
			}
		}
		if b.SkippedCount() != 3 || len(skipped) != 3 {
			t.Fatalf("unexpected skipped count=%d ids=%v", b.SkippedCount(), skipped)
		}

		// Valid doc 5 at v1.
		if err := b.AddMutation(builder.Mutation{
			DocID: 5, Version: 1, Op: builder.MutationUpsert,
			Document: core.NewDocument(5).AddConjunction(core.NewConjunction().In("a", 50)),
		}); err != nil {
			t.Fatal(err)
		}

		full := buildFull(t, builder.FullIndexBuildOption{
			Root: root, Generation: 1, SnapshotWatermark: 10, Fields: fields,
		}, []*core.Document{
			core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 99)),
		})
		deltaDesc, err := b.Build()
		if err != nil {
			t.Fatalf("Delta Build failed after FailSkip: %v", err)
		}
		if deltaDesc.ChangedDocCount != 2 {
			t.Fatalf("expected 2 changed docs (1, 5), got %d", deltaDesc.ChangedDocCount)
		}
		m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
			IndexName: "delta-failskip", Generation: 2, Fields: fields,
			Full: full, Deltas: []manifest.DeltaIndexDescriptor{deltaDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := manifest.PublishManifest(root, "manifest-000002.json", m); err != nil {
			t.Fatal(err)
		}
		ce, err := loader.OpenIndex(root, fields, loader.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer ce.Close()

		// Doc 1 retains valid v1 upsert (a=10), not stale full (a=99) or skipped v2.
		res, err := ce.Retrieve(core.Assignments{"a": 10})
		if err != nil {
			t.Fatal(err)
		}
		assertArtifactIDs(t, res, 1)
		res, err = ce.Retrieve(core.Assignments{"a": 99})
		if err != nil {
			t.Fatal(err)
		}
		assertArtifactIDs(t, res)
		res, err = ce.Retrieve(core.Assignments{"a": 50})
		if err != nil {
			t.Fatal(err)
		}
		assertArtifactIDs(t, res, 5)
	})
}

func TestOpenIndexMultipleDeltasDeleteThenRecreate(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()
	full := buildFull(t, builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 10,
		Fields:            fields,
		Options:           builder.BuildDirectoryOptions{},
	}, []*core.Document{core.NewDocument(7).AddConjunction(core.NewConjunction().In("a", 1))})

	deleteDelta := buildDelta(t, builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 10,
		ToWatermarkInclusive:   11,
		Fields:                 fields,
		Options:                builder.BuildDirectoryOptions{},
	}, []builder.Mutation{{DocID: 7, Version: 1, Op: builder.MutationDelete}})

	recreateDelta := buildDelta(t, builder.DeltaIndexBuildOption{
		Root:                   root,
		Generation:             3,
		FromWatermarkExclusive: 11,
		ToWatermarkInclusive:   12,
		Fields:                 fields,
		Options:                builder.BuildDirectoryOptions{},
	}, []builder.Mutation{
		{DocID: 7, Version: 2, Op: builder.MutationUpsert, Document: core.NewDocument(7).AddConjunction(core.NewConjunction().In("a", 2))},
	})

	m, err := builder.NewSnapshotManifest(builder.SnapshotManifestRequest{
		IndexName:  "multi-delta-test",
		Generation: 3,
		Fields:     fields,
		Full:       full,
		Deltas:     []manifest.DeltaIndexDescriptor{deleteDelta, recreateDelta},
	})
	if err != nil {
		t.Fatalf("NewSnapshotManifest failed: %v", err)
	}
	if err := manifest.PublishManifest(root, "manifest-000003.json", m); err != nil {
		t.Fatal(err)
	}
	ce, err := loader.OpenIndex(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids)
	ids, err = ce.Retrieve(core.Assignments{"a": 2})
	if err != nil {
		t.Fatal(err)
	}
	assertArtifactIDs(t, ids, 7)
}

func TestPublishBuiltDirStripsTempArtifactsAndGCRespectsBuildLock(t *testing.T) {
	root := t.TempDir()
	fields := artifactFields()

	// Build full gen 1 with small spill/wildcard budgets to force .runs and .wildcard-runs creation.
	fb, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 10,
		Fields:            fields,
		Options: builder.BuildDirectoryOptions{
			MaxSpillBufferBytes:        64,
			MaxWildcardEntriesInMemory: 1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if err := fb.AddDocument(core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))); err != nil {
		t.Fatal(err)
	}
	if err := fb.AddDocument(core.NewDocument(2).AddConjunction(core.NewConjunction().Exclude("a", 99))); err != nil {
		t.Fatal(err)
	}
	fullDesc, err := fb.Build()
	if err != nil {
		t.Fatal(err)
	}

	// Published generation directory must NOT contain leftover .runs, .wildcard-runs, or .build.lock.
	for _, artifact := range []string{".runs", ".wildcard-runs", ".build.lock"} {
		if _, err := os.Stat(filepath.Join(root, fullDesc.Path, artifact)); !os.IsNotExist(err) {
			t.Fatalf("published generation dir contains leftover %s", artifact)
		}
	}

	if _, err := builder.Publish(root, builder.PublishRequest{
		IndexName:  "clean-test",
		Generation: 1,
		Fields:     fields,
		Full:       fullDesc,
	}); err != nil {
		t.Fatal(err)
	}

	// Start a second FullIndexBuilder (gen 2), backdate its tmp dir mtime past MinAge,
	// and verify CollectGarbage refuses to remove it while the builder is alive.
	fb2, err := builder.NewFullIndexBuilder(builder.FullIndexBuildOption{
		Root:              root,
		Generation:        2,
		SnapshotWatermark: 20,
		Fields:            fields,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fb2.Close()

	matches, err := filepath.Glob(filepath.Join(root, "tmp", "building-full-*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 active building tmp dir, got %v (err=%v)", matches, err)
	}
	ancient := time.Now().Add(-10 * time.Hour)
	if err := os.Chtimes(matches[0], ancient, ancient); err != nil {
		t.Fatal(err)
	}

	rep, err := manifest.CollectGarbage(root, manifest.GCOptions{
		KeepManifests: 1,
		MinAge:        time.Minute,
	})
	if err != nil {
		t.Fatalf("CollectGarbage failed: %v", err)
	}
	if len(rep.RemovedTmpDirs) != 0 {
		t.Fatalf("CollectGarbage deleted active builder tmp dir: %v", rep.RemovedTmpDirs)
	}
	if _, err := os.Stat(matches[0]); err != nil {
		t.Fatalf("active builder tmp dir should still exist: %v", err)
	}
}
