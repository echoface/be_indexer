package segment

import (
	"testing"
	"unsafe"

	"github.com/echoface/be_indexer/v2/core"
)

func TestSegmentV6ZeroCopyDictAndRangeViews(t *testing.T) {
	if !nativeLittleEndian {
		t.Skip("zero-copy pointer identity test runs on little-endian hosts")
	}

	// 1. FlatDict v6 items borrow directly from 8-byte aligned backing bytes.
	dictBytes, err := EncodeFlatDict(map[string]PostingRef{
		"alpha": {Offset: 0, Count: 1},
		"beta":  {Offset: 16, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Guarantee 8-byte alignment for the input buffer (as mmap guarantees).
	aligned := make([]uint64, (len(dictBytes)+7)/8)
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&aligned[0])), len(dictBytes))
	copy(raw, dictBytes)

	d, err := NewFlatDict(raw)
	if err != nil {
		t.Fatal(err)
	}
	if unsafe.Pointer(&d.items[0]) != unsafe.Pointer(&raw[flatDictHeaderSize]) {
		t.Fatalf("expected FlatDict items to be zero-copy mapped")
	}
	if ref, ok := d.FindString("beta"); !ok || ref.Offset != 16 || ref.Count != 2 {
		t.Fatalf("FindString failed: ref=%+v ok=%v", ref, ok)
	}

	// 2. RangeIndex v6 (BEIRNG3) nodes, pointKeys, pointOff borrow zero-copy.
	rangeBytes, err := BuildRangeIndex([]Interval{
		{Lo: 10, Hi: 10, Entry: mkE(1, 1)},
		{Lo: 20, Hi: 50, Entry: mkE(1, 2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	alignedR := make([]uint64, (len(rangeBytes)+7)/8)
	rawR := unsafe.Slice((*byte)(unsafe.Pointer(&alignedR[0])), len(rangeBytes))
	copy(rawR, rangeBytes)

	ri, err := NewRangeReader(rawR)
	if err != nil {
		t.Fatal(err)
	}
	if unsafe.Pointer(&ri.nodes[0]) != unsafe.Pointer(&rawR[16]) {
		t.Fatalf("expected RangeIndex nodes to be zero-copy mapped")
	}
	keysOff := 16 + int(ri.nodeCount)*rangeNodeRecordSize
	if unsafe.Pointer(&ri.pointKeys[0]) != unsafe.Pointer(&rawR[keysOff]) {
		t.Fatalf("expected RangeIndex pointKeys to be zero-copy mapped")
	}
	offsOff := keysOff + len(ri.pointKeys)*8
	if unsafe.Pointer(&ri.pointOff[0]) != unsafe.Pointer(&rawR[offsOff]) {
		t.Fatalf("expected RangeIndex pointOff to be zero-copy mapped")
	}
}

func TestSortedPostingMergerSpillsHotSingleKeyOnByteBudget(t *testing.T) {
	tmp := t.TempDir()
	// Byte budget of 512 bytes forces multiple spills even for a SINGLE hot key!
	m := NewSortedPostingMerger(512, tmp)
	for i := 0; i < 200; i++ {
		if err := m.Add([]byte("hot_gender_M"), []core.EntryID{core.EntryID(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.runFiles) == 0 {
		t.Fatalf("expected hot low-cardinality key to spill under byte budget")
	}
	groups, err := m.Merge()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || string(groups[0].Key) != "hot_gender_M" || len(groups[0].Entries) != 200 {
		t.Fatalf("unexpected merged hot key result: groups=%d", len(groups))
	}
}
