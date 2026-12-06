package core

import (
	"testing"
)

func TestEntryIDV6OrderingAndDocSkip(t *testing.T) {
	// Signed DocIDs must sort strictly ascending within each K group.
	ids := []DocID{-MaxDocID, -100, -1, 0, 1, 100, MaxDocID}
	for _, k := range []int{0, 1, 127, 255} {
		var prev EntryID
		for idxDoc, docID := range ids {
			start := DocStartEntryID(k, docID)
			next := DocNextEntryID(k, docID)
			if start >= next {
				t.Fatalf("k=%d doc=%d: start %x >= next %x", k, docID, start, next)
			}
			if next >= EndEntryID {
				t.Fatalf("k=%d doc=%d: next %x must stay < EndEntryID", k, docID, next)
			}
			if idxDoc > 0 && prev >= start {
				t.Fatalf("k=%d doc=%d: order broken prev=%x >= start=%x", k, docID, prev, start)
			}
			// All conjunction indexes 0..255 of the same docID sit contiguously in [start, next).
			c0Excl := NewEntryID(NewConjID(docID, 0, k), false)
			c0Incl := NewEntryID(NewConjID(docID, 0, k), true)
			c255Excl := NewEntryID(NewConjID(docID, 255, k), false)
			c255Incl := NewEntryID(NewConjID(docID, 255, k), true)
			if c0Excl != start {
				t.Fatalf("k=%d doc=%d: c0Excl %x != start %x", k, docID, c0Excl, start)
			}
			if !(c0Excl < c0Incl && c0Incl < c255Excl && c255Excl < c255Incl && c255Incl < next) {
				t.Fatalf("k=%d doc=%d: intra-doc ordering broken", k, docID)
			}
			// Round-trip decode.
			cj := c255Incl.ConjID()
			if cj.DocID() != docID || cj.Index() != 255 || cj.IncludeCount() != k {
				t.Fatalf("round-trip mismatch: got %s want <%d,255,%d>", cj, docID, k)
			}
			prev = c255Incl
		}
	}
}

func TestValidateSchemaCompatible(t *testing.T) {
	base := Schema{
		"city": {IndexType: IndexNameDefault},
		"age":  {IndexType: IndexNameExtendRange, Encoder: IndexNameExtendRange},
	}
	superset := Schema{
		"city":   {IndexType: IndexNameDefault, Encoder: IndexNameDefault},
		"age":    {IndexType: IndexNameExtendRange, Encoder: IndexNameExtendRange},
		"gender": {IndexType: IndexNameDefault},
	}
	if err := ValidateSchemaCompatible(base, superset); err != nil {
		t.Fatalf("superset schema must be compatible: %v", err)
	}
	if err := ValidateSchemaCompatible(superset, base); err == nil {
		t.Fatalf("missing artifact field must be rejected")
	}
	changed := Schema{
		"city": {IndexType: IndexNameACMatcher, Encoder: IndexNameACMatcher},
		"age":  {IndexType: IndexNameExtendRange, Encoder: IndexNameExtendRange},
	}
	if err := ValidateSchemaCompatible(base, changed); err == nil {
		t.Fatalf("changed IndexType/Encoder must be rejected")
	}
}
