package segment

import (
	"bytes"
	"testing"

	"github.com/echoface/be_indexer/v2/core"
)

func TestFlatPostingList(t *testing.T) {
	entries := []core.EntryID{
		10, 20, 30, 40, 50,
	}

	buf, err := EncodeFlatPostingList(entries)
	if err != nil {
		t.Fatal(err)
	}

	pl, err := NewFlatPostingList(buf)
	if err != nil {
		t.Fatal(err)
	}

	if pl.count != 5 {
		t.Fatalf("expected count 5, got %d", pl.count)
	}

	cursor := pl.NewPostingCursor()

	if cursor.Current() != 10 {
		t.Fatalf("expected 10, got %d", cursor.Current())
	}

	// SkipTo middle
	if e := cursor.SkipTo(25); e != 30 {
		t.Fatalf("expected 30, got %d", e)
	}

	// SkipTo exact
	if e := cursor.SkipTo(40); e != 40 {
		t.Fatalf("expected 40, got %d", e)
	}

	// SkipTo end
	if e := cursor.SkipTo(100); e != core.EndEntryID {
		t.Fatalf("expected EndEntryID, got %d", e)
	}
}

// TestFlatPostingListAlignment verifies the writer's alignment invariant:
//   - each posting block starts at a file offset that is a multiple of 8;
//   - the EntryID array starts at block offset 8 (header is 8 bytes);
//
// Together these guarantee an 8-byte aligned uint64 view whenever the segment
// backing memory is 8-byte aligned (os.ReadFile / mmap both return such bases).
func TestFlatPostingListAlignment(t *testing.T) {
	// Build a segment with several terms of varying posting counts so the
	// block layout exercises odd-length lists.
	buf := new(bytes.Buffer)
	w := NewInMemorySegmentBuilder(buf)
	w.AddField("age", core.FieldOption{})
	_ = w.AddRecord("age", "18", []core.EntryID{makeE(1, 10), makeE(1, 20), makeE(1, 30)})
	_ = w.AddRecord("age", "19", []core.EntryID{makeE(1, 11)})
	_ = w.AddRecord("age", "20", []core.EntryID{makeE(1, 12), makeE(1, 22)})
	if err := w.Write(); err != nil {
		t.Fatal(err)
	}

	reader, err := NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	checked := 0
	for blockName, def := range reader.meta.BlockIndex {
		if def.Kind != BlockKindPostings {
			continue
		}
		checked++
		if def.Offset%8 != 0 {
			t.Fatalf("posting block %s starts at unaligned file offset %d", blockName, def.Offset)
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one postings block to check alignment")
	}

	// Header size invariant: EntryID array begins at offset 8 inside a list.
	pl, err := EncodeFlatPostingList([]core.EntryID{1})
	if err != nil {
		t.Fatal(err)
	}
	if len(pl) != postingHeaderSize+8 || postingHeaderSize != 8 {
		t.Fatalf("unexpected posting list header layout: len=%d header=%d", len(pl), postingHeaderSize)
	}
	// Each serialized list length is a multiple of 8 so concatenation preserves alignment.
	if len(pl)%8 != 0 {
		t.Fatalf("posting list length %d not multiple of 8", len(pl))
	}
}
