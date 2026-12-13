package engine_test

import (
	"bytes"
	"errors"
	"sort"
	"testing"

	"github.com/echoface/be_indexer/v2/builder"
	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/engine"
	"github.com/echoface/be_indexer/v2/segment"
)

func buildCompositeTestEngine(t *testing.T, docs []*core.Document) *engine.BooleanEngine {
	t.Helper()
	fields := core.Schema{
		"a": {Encoder: "number"},
		"b": {Encoder: "number"},
	}
	buf := new(bytes.Buffer)
	err := builder.BuildSegmentFromDocs(buf, fields, docs, builder.BuildSegmentFromDocsOptions{})
	if err != nil {
		t.Fatalf("BuildSegmentFromDocs failed: %v", err)
	}
	seg, err := segment.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewSegmentReader failed: %v", err)
	}
	eng, err := engine.NewBooleanEngine(fields, []*segment.SegmentReader{seg})
	if err != nil {
		t.Fatalf("NewBooleanEngine failed: %v", err)
	}
	return eng
}

func sortedIDs(ids core.DocIDList) core.DocIDList {
	out := append(core.DocIDList(nil), ids...)
	sort.Sort(out)
	return out
}

func assertIDs(t *testing.T, got core.DocIDList, want ...core.DocID) {
	t.Helper()
	got = sortedIDs(got)
	if len(got) != len(want) {
		t.Fatalf("ids length mismatch: got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids mismatch: got=%v want=%v", got, want)
		}
	}
}

type compositeCollector struct {
	ids []core.DocID
}

func (c *compositeCollector) Add(id core.DocID) core.CollectResult {
	c.ids = append(c.ids, id)
	return core.CollectContinue
}

func collectComposite(t *testing.T, ce *engine.CompositeEngine, query core.Assignments) core.DocIDList {
	t.Helper()
	collector := &compositeCollector{}
	if err := ce.RetrieveWithCollector(query, collector); err != nil {
		t.Fatal(err)
	}
	return collector.ids
}

func TestCompositeEngine_UpdateStillMatchesUsesDelta(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		Generation:   2,
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(1),
	})

	b, err := ce.Retrieve(core.Assignments{"a": 2})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids, 1)

	b, err = ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	ids = bitmapToSlice(b)
	assertIDs(t, ids)
}

func TestCompositeEngine_RetrieveTopK(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		Generation:   2,
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(2),
		DeletedDocs:  core.NewBitmapDocSet(4),
	})

	// Doc 2 is superseded by delta (changed, full-side filtered); doc 4 is
	// deleted (delta-side filtered). Remaining candidates: 1, 3.
	got, err := ce.RetrieveTopK(core.Assignments{"a": 1}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].DocID != 1 || got[1].DocID != 3 {
		t.Fatalf("want [1 3], got %v", got)
	}
}

func TestCompositeEngine_UpdateNoLongerMatchesRemovesFull(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(2),
	})

	b, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids)
}

func TestCompositeEngine_DeleteRemovesFull(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		FullEngine:  full,
		ChangedDocs: core.NewBitmapDocSet(3),
		DeletedDocs: core.NewBitmapDocSet(3),
	})

	b, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids)
}

func TestCompositeEngine_DeleteThenRecreateReturnsDelta(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(4),
		// DeletedDocs is empty because the latest mutation is recreate/upsert.
		DeletedDocs: core.NewBitmapDocSet(),
	})

	b, err := ce.Retrieve(core.Assignments{"a": 2})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids, 4)
}

func TestCompositeEngine_DeduplicatesFinalResult(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(5).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(5).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(5),
	})

	b, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids, 5)
}

func TestCompositeEngine_ExcludeMissingSemantics(t *testing.T) {
	idx := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(6).AddConjunction(core.NewConjunction().In("a", 1).NotIn("b", 2)),
		core.NewDocument(7).AddConjunction(core.NewConjunction().NotIn("b", 2)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{FullEngine: idx})

	b, err := ce.Retrieve(core.Assignments{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	ids := bitmapToSlice(b)
	assertIDs(t, ids, 6, 7)

	b, err = ce.Retrieve(core.Assignments{"a": 1, "b": 3})
	if err != nil {
		t.Fatal(err)
	}
	ids = bitmapToSlice(b)
	assertIDs(t, ids, 6, 7)

	b, err = ce.Retrieve(core.Assignments{"a": 1, "b": 2})
	if err != nil {
		t.Fatal(err)
	}
	ids = bitmapToSlice(b)
	assertIDs(t, ids)

	b, err = ce.Retrieve(core.Assignments{"a": 1, "b": []int{}})
	if err != nil {
		t.Fatal(err)
	}
	ids = bitmapToSlice(b)
	assertIDs(t, ids, 6, 7)
}

func TestCompositeEngine_RetrieveWithCollectorFinalDocIDs(t *testing.T) {
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta := buildCompositeTestEngine(t, []*core.Document{
		// doc 1 is updated but still matches; doc 3 is recreated and matches.
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
		// doc 4 is updated and no longer matches a=1.
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta},
		ChangedDocs:  core.NewBitmapDocSet(1, 2, 3, 4),
		// doc 2 is deleted; doc 3's latest state is recreate/upsert.
		DeletedDocs: core.NewBitmapDocSet(2),
	})

	assertIDs(t, collectComposite(t, ce, core.Assignments{"a": 1}), 1, 3)
}

func TestCompositeEngine_RetrieveWithCollectorDeduplicatesAcrossDeltas(t *testing.T) {
	delta1 := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(8).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	delta2 := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(8).AddConjunction(core.NewConjunction().In("a", 1)),
	})
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		DeltaEngines: []*engine.BooleanEngine{delta1, delta2},
		ChangedDocs:  core.NewBitmapDocSet(8),
	})

	assertIDs(t, collectComposite(t, ce, core.Assignments{"a": 1}), 8)
}

func TestCompositeEngine_RetrieveWithCollectorRejectsNil(t *testing.T) {
	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{})
	if err := ce.RetrieveWithCollector(nil, nil); !errors.Is(err, core.ErrNilResultCollector) {
		t.Fatalf("expected ErrNilResultCollector, got %v", err)
	}
}

func TestCompositeEngine_MultiDeltaRetrieveMatchesOracle(t *testing.T) {
	// Full corpus with negative, zero, positive DocIDs, K=0 wildcard, and multi-conjunction docs.
	full := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(-100).AddConjunction(
			core.NewConjunction().In("a", 1),
			core.NewConjunction().In("a", 2).In("b", 10),
		),
		core.NewDocument(-5).AddConjunction(core.NewConjunction().NotIn("b", 99)), // K=0 wildcard
		core.NewDocument(0).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(4).AddConjunction(core.NewConjunction().In("a", 1)),
	})

	// Delta 1: updates 0, 1, 3; deletes 2 (handled via sidecar); creates wildcard doc 5.
	delta1 := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(0).AddConjunction(core.NewConjunction().In("a", 2)),
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1).NotIn("b", 99)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 1)),
		core.NewDocument(5).AddConjunction(core.NewConjunction().NotIn("b", 99)), // K=0 wildcard
	})
	// Delta 2: deletes 1; recreates 2; updates 3 (stops matching a=1); creates 6.
	delta2 := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1).In("b", 20)),
		core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 2)),
		core.NewDocument(6).AddConjunction(core.NewConjunction().In("a", 2)),
	})
	// Delta 3: updates 0 again; deletes 4 and 6; updates wildcard 5 (vetoed on b=88 instead of 99); creates 7.
	delta3 := buildCompositeTestEngine(t, []*core.Document{
		core.NewDocument(0).AddConjunction(
			core.NewConjunction().In("a", 1),
			core.NewConjunction().In("b", 20),
		),
		core.NewDocument(5).AddConjunction(core.NewConjunction().NotIn("b", 88)), // K=0 wildcard
		core.NewDocument(7).AddConjunction(
			core.NewConjunction().In("a", 1),
			core.NewConjunction().In("a", 2),
		),
	})

	// Superseded delta versions masked via SetHiddenDocs (mirrors loader.loadDeltas).
	hidden1 := core.NewBitmapDocSet(0, 1, 2, 3, 4, 5, 6, 7)
	hidden2 := core.NewBitmapDocSet(0, 4, 5, 6, 7)
	delta1.SetHiddenDocs(hidden1)
	delta2.SetHiddenDocs(hidden2)

	changedDocs := core.NewBitmapDocSet(0, 1, 2, 3, 4, 5, 6, 7)
	deletedDocs := core.NewBitmapDocSet(1, 4, 6) // doc 2 was deleted in delta1 then recreated in delta2

	ce := engine.NewCompositeEngine(&engine.IndexSnapshot{
		Generation:   4,
		FullEngine:   full,
		DeltaEngines: []*engine.BooleanEngine{delta1, delta2, delta3},
		ChangedDocs:  changedDocs,
		DeletedDocs:  deletedDocs,
	})
	defer ce.Close()

	queries := []struct {
		name  string
		q     core.Assignments
		wants []core.DocID
	}{
		{
			name:  "a=1 without b veto",
			q:     core.Assignments{"a": 1},
			wants: []core.DocID{-100, -5, 0, 5, 7},
		},
		{
			name:  "a=1, b=20 matches recreated doc 2 and multi-conjunction doc 0",
			q:     core.Assignments{"a": 1, "b": 20},
			wants: []core.DocID{-100, -5, 0, 2, 5, 7},
		},
		{
			name:  "b=99 vetoes full wildcard -5 while delta3 wildcard 5 remains visible",
			q:     core.Assignments{"a": 1, "b": 99},
			wants: []core.DocID{-100, 0, 5, 7},
		},
		{
			name:  "b=88 vetoes delta3 wildcard 5 while full wildcard -5 remains visible",
			q:     core.Assignments{"a": 2, "b": 88},
			wants: []core.DocID{-5, 3, 7},
		},
		{
			name:  "a=2, b=10 matches full multi-conjunction -100, delta2 doc 3, delta3 doc 7, and wildcards",
			q:     core.Assignments{"a": 2, "b": 10},
			wants: []core.DocID{-100, -5, 3, 5, 7},
		},
		{
			name:  "empty assignments matches only visible K=0 wildcards",
			q:     core.Assignments{},
			wants: []core.DocID{-5, 5},
		},
	}

	deltas := []*engine.BooleanEngine{delta1, delta2, delta3}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			// Compute oracle directly from (fullVisible \ changedDocs) ∪ (⋃ deltaVisible_i \ deletedDocs).
			oracleSet, err := full.Retrieve(tc.q)
			if err != nil {
				t.Fatalf("full.Retrieve: %v", err)
			}
			oracleSet.AndNot(changedDocs)

			deltaUnion := core.NewBitmapDocSet()
			for i, de := range deltas {
				ds, err := de.Retrieve(tc.q)
				if err != nil {
					t.Fatalf("delta[%d].Retrieve: %v", i, err)
				}
				deltaUnion.Or(ds)
			}
			deltaUnion.AndNot(deletedDocs)
			oracleSet.Or(deltaUnion)

			gotSet, err := ce.Retrieve(tc.q)
			if err != nil {
				t.Fatalf("ce.Retrieve: %v", err)
			}
			gotIDs := sortedIDs(bitmapToSlice(gotSet))
			oracleIDs := sortedIDs(bitmapToSlice(oracleSet))
			assertIDs(t, gotIDs, tc.wants...)
			assertIDs(t, gotIDs, oracleIDs...)

			// Plain collector (non-DuplicateTolerantCollector) must match 100%.
			collIDs := collectComposite(t, ce, tc.q)
			assertIDs(t, collIDs, oracleIDs...)

			// Unscored TopK path (delta-first competitive wrapper) must match 100%.
			topKDocs, err := ce.RetrieveTopK(tc.q, 100, nil)
			if err != nil {
				t.Fatalf("ce.RetrieveTopK: %v", err)
			}
			topKIDs := make(core.DocIDList, len(topKDocs))
			for i, sd := range topKDocs {
				topKIDs[i] = sd.DocID
			}
			assertIDs(t, topKIDs, oracleIDs...)
		})
	}

	// nil and empty CompositeEngine must return a non-nil empty BitmapDocSet with nil error.
	var nilCE *engine.CompositeEngine
	for _, ceCase := range []*engine.CompositeEngine{nilCE, engine.NewCompositeEngine(&engine.IndexSnapshot{})} {
		res, err := ceCase.Retrieve(core.Assignments{"a": 1})
		if err != nil {
			t.Fatalf("expected nil error for empty/nil CompositeEngine, got %v", err)
		}
		if res == nil || res.Cardinality() != 0 {
			t.Fatalf("expected non-nil empty BitmapDocSet, got %v", res)
		}
	}
}
