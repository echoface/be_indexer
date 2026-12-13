package builder_test

import (
	"testing"

	"github.com/echoface/be_indexer/v2/builder"
	"github.com/echoface/be_indexer/v2/core"
)

func TestBuildDeltaPlanKeepsLatestMutation(t *testing.T) {
	oldDoc := core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))
	newDoc := core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 2))
	plan, err := builder.BuildDeltaPlan([]builder.Mutation{
		{DocID: 1, Version: 1, Op: builder.MutationUpsert, Document: oldDoc},
		{DocID: 1, Version: 2, Op: builder.MutationUpsert, Document: newDoc},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.ChangedDocs) != 1 || plan.ChangedDocs[0] != 1 {
		t.Fatalf("unexpected changed docs: %v", plan.ChangedDocs)
	}
	if len(plan.DeletedDocs) != 0 {
		t.Fatalf("unexpected deleted docs: %v", plan.DeletedDocs)
	}
	if len(plan.Documents) != 1 || plan.Documents[0].Version != 2 {
		t.Fatalf("unexpected delta docs: %+v", plan.Documents)
	}
}

func TestBuildDeltaPlanDeleteWinsLatest(t *testing.T) {
	doc := core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 1))
	plan, err := builder.BuildDeltaPlan([]builder.Mutation{
		{DocID: 2, Version: 1, Op: builder.MutationUpsert, Document: doc},
		{DocID: 2, Version: 3, Op: builder.MutationDelete},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Documents) != 0 {
		t.Fatalf("delete latest should not emit docs: %+v", plan.Documents)
	}
	if len(plan.ChangedDocs) != 1 || plan.ChangedDocs[0] != 2 {
		t.Fatalf("unexpected changed docs: %v", plan.ChangedDocs)
	}
	if len(plan.DeletedDocs) != 1 || plan.DeletedDocs[0] != 2 {
		t.Fatalf("unexpected deleted docs: %v", plan.DeletedDocs)
	}
}

func TestBuildDeltaPlanRecreateAfterDelete(t *testing.T) {
	doc := core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 7))
	plan, err := builder.BuildDeltaPlan([]builder.Mutation{
		{DocID: 3, Version: 4, Op: builder.MutationDelete},
		{DocID: 3, Version: 5, Op: builder.MutationUpsert, Document: doc},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Documents) != 1 || plan.Documents[0].ID != 3 || plan.Documents[0].Version != 5 {
		t.Fatalf("unexpected docs: %+v", plan.Documents)
	}
	if len(plan.DeletedDocs) != 0 {
		t.Fatalf("recreate should clear final delete: %v", plan.DeletedDocs)
	}
}

func TestBuildDeltaPlanRejectsInvalidUpsert(t *testing.T) {
	if _, err := builder.BuildDeltaPlan([]builder.Mutation{{DocID: 1, Version: 1, Op: builder.MutationUpsert}}); err == nil {
		t.Fatal("expected nil document error")
	}
	if _, err := builder.BuildDeltaPlan([]builder.Mutation{{DocID: 1, Version: 1, Op: builder.MutationUpsert, Document: core.NewDocument(2)}}); err == nil {
		t.Fatal("expected doc id mismatch error")
	}
}

func TestBuildDeltaPlanEqualAndStaleVersionsAndImmutability(t *testing.T) {
	// Equal Version=0 mutations follow arrival order (last-write-wins),
	// stale older versions do not overwrite newer versions, and caller Docs are untouched.
	d1 := core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 1))
	d2 := core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", 2))
	d3 := core.NewDocument(2).AddConjunction(core.NewConjunction().In("a", 10))
	d4 := core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 20))
	d4Stale := core.NewDocument(3).AddConjunction(core.NewConjunction().In("a", 99))

	plan, err := builder.BuildDeltaPlan([]builder.Mutation{
		{DocID: 1, Version: 0, Op: builder.MutationUpsert, Document: d1},
		{DocID: 1, Version: 0, Op: builder.MutationUpsert, Document: d2},
		{DocID: 2, Version: 0, Op: builder.MutationDelete},
		{DocID: 2, Version: 0, Op: builder.MutationUpsert, Document: d3},
		{DocID: 3, Version: 5, Op: builder.MutationUpsert, Document: d4},
		{DocID: 3, Version: 3, Op: builder.MutationUpsert, Document: d4Stale},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.DeletedDocs) != 0 {
		t.Fatalf("delete-then-upsert at Version=0 should keep upsert, got deletes=%v", plan.DeletedDocs)
	}
	if len(plan.Documents) != 3 {
		t.Fatalf("expected 3 docs, got %d", len(plan.Documents))
	}
	byID := map[core.DocID]*core.Document{}
	for _, doc := range plan.Documents {
		byID[doc.ID] = doc
	}
	if got := byID[1].Cons[0].Constraints["a"][0].Value; got != 2 {
		t.Fatalf("doc 1 expected latest Version=0 value 2, got %v", got)
	}
	if byID[3].Version != 5 || byID[3].Cons[0].Constraints["a"][0].Value != 20 {
		t.Fatalf("doc 3 expected version 5 value 20, got v=%d val=%v", byID[3].Version, byID[3].Cons[0].Constraints["a"][0].Value)
	}
	if d4.Version != 0 {
		t.Fatalf("caller-owned Document.Version was mutated: got %d, want 0", d4.Version)
	}
}
