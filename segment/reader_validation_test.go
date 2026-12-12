package segment

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/echoface/be_indexer/core"
	. "github.com/smartystreets/goconvey/convey"
)

func TestLittleEndianViews(t *testing.T) {
	Convey("aligned and unaligned integer views preserve the file's byte order", t, func() {
		for _, forcePortable := range []bool{false, true} {
			for _, offset := range []int{0, 1} {
				storage := make([]uint64, 4)
				backing := unsafe.Slice((*byte)(unsafe.Pointer(&storage[0])), 32)
				raw := backing[offset : offset+16]
				binary.LittleEndian.PutUint64(raw[:8], 0x0102030405060708)
				binary.LittleEndian.PutUint64(raw[8:], 0x8070605040302010)
				little := nativeLittleEndian && !forcePortable
				entries := mapLittleEndian[core.EntryID](raw, 2, little)
				So(entries, ShouldResemble, []core.EntryID{0x0102030405060708, 0x8070605040302010})
				words := mapLittleEndian[uint32](raw, 4, little)
				So(words, ShouldResemble, []uint32{0x05060708, 0x01020304, 0x40302010, 0x80706050})
				So(unsafe.Pointer(&entries[0]) == unsafe.Pointer(&raw[0]), ShouldEqual, little && offset == 0)
				So(unsafe.Pointer(&words[0]) == unsafe.Pointer(&raw[0]), ShouldEqual, little && offset == 0)
			}
		}
		So(mapEntryIDs(nil, 0), ShouldBeNil)
		So(mapUint32s(nil, 0), ShouldBeNil)
	})
}

func TestRangeReaderStructuralValidation(t *testing.T) {
	Convey("malformed ranges are rejected before any query", t, func() {
		cases := map[string][]byte{
			"cycle":                 encodeRangeIndex([]nodeRecord{{left: 0, right: 0}}, nil, nil, nil),
			"out of bounds child":   encodeRangeIndex([]nodeRecord{{left: 1, right: 2}}, nil, nil, nil),
			"one missing child":     encodeRangeIndex([]nodeRecord{{left: -1, right: 0}}, nil, nil, nil),
			"invalid leaf marker":   encodeRangeIndex([]nodeRecord{{left: -2, right: -2}}, nil, nil, nil),
			"unreachable node":      encodeRangeIndex([]nodeRecord{{left: -1, right: -1}, {left: -1, right: -1}}, nil, nil, nil),
			"bad posting":           encodeRangeIndex([]nodeRecord{{left: -1, right: -1, postOff: 9}}, nil, nil, nil),
			"point without posting": encodeRangeIndex(nil, []int64{1}, []uint64{0}, nil),
			"point offset overflow": encodeRangeIndex(nil, []int64{1}, []uint64{math.MaxUint64}, nil),
		}
		pl, err := EncodeFlatPostingList([]core.EntryID{mkE(1, 1)})
		So(err, ShouldBeNil)
		cases["unsorted points"] = encodeRangeIndex(nil, []int64{2, 1}, []uint64{1, 1}, pl)
		cases["duplicate points"] = encodeRangeIndex(nil, []int64{1, 1}, []uint64{1, 1}, pl)
		cases["unaligned posting"] = encodeRangeIndex(nil, []int64{1}, []uint64{2}, pl)
		cases["truncated posting"] = encodeRangeIndex(nil, []int64{1}, []uint64{1}, pl[:8])
		oversize := encodeRangeIndex(nil, nil, nil, nil)
		binary.LittleEndian.PutUint32(oversize[8:12], math.MaxUint32)
		cases["overflowing node count"] = oversize
		for name, data := range cases {
			Convey(name, func() {
				_, err := NewRangeReader(data)
				So(err, ShouldNotBeNil)
			})
		}
	})
	Convey("unbounded ranges have no duplicate MinInt64 boundary", t, func() {
		data, err := BuildRangeIndex([]Interval{{Lo: math.MinInt64, Hi: math.MaxInt64, Entry: mkE(1, 7)}})
		So(err, ShouldBeNil)
		ri, err := NewRangeReader(data)
		So(err, ShouldBeNil)
		for _, q := range []int64{math.MinInt64, 0, math.MaxInt64} {
			iters, err := ri.Stab(q)
			So(err, ShouldBeNil)
			So(len(iters), ShouldEqual, 1)
			So(iters[0].Current(), ShouldEqual, mkE(1, 7))
		}
	})
}

func TestPostingAndDictionaryValidation(t *testing.T) {
	Convey("posting count arithmetic and reference metadata are checked", t, func() {
		data := make([]byte, 8)
		binary.LittleEndian.PutUint32(data, 1<<29) // wraps an int byte length on 386
		_, err := NewFlatPostingList(data)
		So(err, ShouldNotBeNil)
		data, err = EncodeFlatPostingList([]core.EntryID{1})
		So(err, ShouldBeNil)
		for _, ref := range []PostingRef{{Offset: math.MaxUint64, Count: 1}, {Count: 2}, {Count: 0}} {
			_, err := NewPostingListAt(data, ref)
			So(err, ShouldNotBeNil)
		}
	})
	Convey("dictionary offsets and lexical order are validated on open", t, func() {
		data, err := EncodeFlatDict(map[string]PostingRef{"a": {Count: 1}, "b": {Count: 1}})
		So(err, ShouldBeNil)
		for _, mutate := range []func([]byte){
			func(b []byte) { binary.LittleEndian.PutUint32(b[:4], 1<<28) },
			func(b []byte) { binary.LittleEndian.PutUint32(b[4:8], 0) },
			func(b []byte) { binary.LittleEndian.PutUint32(b[8:12], math.MaxUint32) },
			func(b []byte) { binary.LittleEndian.PutUint32(b[24:28], 8) },
			func(b []byte) { b[len(b)-1] = 'a' },
		} {
			bad := append([]byte(nil), data...)
			mutate(bad)
			_, err := NewFlatDict(bad)
			So(err, ShouldNotBeNil)
		}
	})
}

func TestSegmentCrossBlockValidation(t *testing.T) {
	Convey("valid checksums do not hide invalid posting references", t, func() {
		for _, kind := range []string{core.IndexNameDefault, core.IndexNameACMatcher} {
			buf := new(bytes.Buffer)
			b := NewInMemorySegmentBuilder(buf)
			So(b.AddField("a", core.FieldOption{IndexType: kind}), ShouldBeNil)
			So(b.AddRecord("a", "term", []core.EntryID{mkE(1, 1)}), ShouldBeNil)
			So(b.Write(), ShouldBeNil)
			data := buf.Bytes()
			off := binary.LittleEndian.Uint64(data[len(data)-8:])
			var meta MetaBlock
			So(json.Unmarshal(data[off:len(data)-8], &meta), ShouldBeNil)
			delete(meta.BlockIndex, plBlockName("a"))
			metadata, err := json.Marshal(meta)
			So(err, ShouldBeNil)
			bad := append(append([]byte(nil), data[:off]...), metadata...)
			bad = binary.LittleEndian.AppendUint64(bad, off)
			for _, mode := range []BlockChecksumMode{BlockChecksumOnOpen, BlockChecksumDisabled} {
				_, err := NewSegmentReaderWithOptions(bad, ReaderOptions{BlockChecksumMode: mode})
				So(err, ShouldNotBeNil)
			}
		}
	})

	Convey("tampered block key or container kind mismatches are rejected on open", t, func() {
		buf := new(bytes.Buffer)
		b := NewInMemorySegmentBuilder(buf)
		So(b.AddField("a", core.FieldOption{IndexType: core.IndexNameDefault}), ShouldBeNil)
		So(b.AddRecord("a", "term", []core.EntryID{mkE(1, 1)}), ShouldBeNil)
		So(b.Write(), ShouldBeNil)
		data := buf.Bytes()
		off := binary.LittleEndian.Uint64(data[len(data)-8:])

		rewriteMeta := func(src []byte, srcOff uint64, mutate func(*MetaBlock)) []byte {
			var meta MetaBlock
			So(json.Unmarshal(src[srcOff:len(src)-8], &meta), ShouldBeNil)
			mutate(&meta)
			mb, err := json.Marshal(meta)
			So(err, ShouldBeNil)
			out := append(append([]byte(nil), src[:srcOff]...), mb...)
			return binary.LittleEndian.AppendUint64(out, srcOff)
		}

		// 1. Mismatched BlockIndex map key vs Field/Kind.
		badKey := rewriteMeta(data, off, func(m *MetaBlock) {
			def := m.BlockIndex[dictBlockName("a")]
			delete(m.BlockIndex, dictBlockName("a"))
			m.BlockIndex["a_dict"] = def
		})
		for _, mode := range []BlockChecksumMode{BlockChecksumOnOpen, BlockChecksumDisabled} {
			_, err := NewSegmentReaderWithOptions(badKey, ReaderOptions{BlockChecksumMode: mode})
			So(err, ShouldNotBeNil)
		}

		// 2. Deleting index block while leaving postings block must fail open validation.
		missingIdx := rewriteMeta(data, off, func(m *MetaBlock) {
			delete(m.BlockIndex, dictBlockName("a"))
		})
		for _, mode := range []BlockChecksumMode{BlockChecksumOnOpen, BlockChecksumDisabled} {
			_, err := NewSegmentReaderWithOptions(missingIdx, ReaderOptions{BlockChecksumMode: mode})
			So(err, ShouldNotBeNil)
		}

		// 3. Index block kind disagreeing with field IndexType must fail.
		abuf := new(bytes.Buffer)
		ab := NewInMemorySegmentBuilder(abuf)
		So(ab.AddField("k", core.FieldOption{IndexType: core.IndexNameACMatcher, Encoder: core.IndexNameACMatcher}), ShouldBeNil)
		So(ab.AddRecord("k", "term", []core.EntryID{mkE(1, 1)}), ShouldBeNil)
		So(ab.Write(), ShouldBeNil)
		adata := abuf.Bytes()
		aoff := binary.LittleEndian.Uint64(adata[len(adata)-8:])
		wrongKind := rewriteMeta(adata, aoff, func(m *MetaBlock) {
			m.Fields[0].IndexType = core.IndexNameDefault
			h, err := schemaHashFromFieldDumps(m.Fields)
			So(err, ShouldBeNil)
			m.SchemaHash = h
		})
		for _, mode := range []BlockChecksumMode{BlockChecksumOnOpen, BlockChecksumDisabled} {
			_, err := NewSegmentReaderWithOptions(wrongKind, ReaderOptions{BlockChecksumMode: mode})
			So(err, ShouldNotBeNil)
		}
	})
}

func TestBlockWriterRejectsDuplicateAndOpenStream(t *testing.T) {
	buf := new(bytes.Buffer)
	var off uint64
	idx := map[string]BlockDef{}
	sums := map[string]string{}
	bw := newSegmentBlockWriter("tag", buf, &off, idx, sums)
	s1, err := bw.OpenBlock("dict")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bw.OpenBlock("dict"); err == nil {
		t.Fatal("expected error opening second block stream while first is open")
	}
	_, _ = s1.Write([]byte("hello"))
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bw.WriteBlock("dict", []byte("world")); err == nil || !strings.Contains(err.Error(), "duplicate block") {
		t.Fatalf("expected duplicate block error, got %v", err)
	}
}

func TestSegmentReader_LifecycleNoFinalizerUAFAndClosedErrors(t *testing.T) {
	buf := new(bytes.Buffer)
	b := NewInMemorySegmentBuilder(buf)
	if err := b.AddField("city", core.FieldOption{}); err != nil {
		t.Fatal(err)
	}
	e := mkE(1, 42)
	if err := b.AddRecord("city", "bj", []core.EntryID{e}); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "seg.bei")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	var closeReader func() error
	resolved := func() *ResolvedField {
		sr, err := OpenSegmentFile(path, OpenFileOptions{})
		if err != nil {
			t.Fatal(err)
		}
		closeReader = sr.Close
		rf, ok := sr.ResolveField("city")
		if !ok {
			t.Fatal("expected ResolveField to succeed")
		}
		return rf
	}()

	for i := 0; i < 5; i++ {
		runtime.GC()
	}
	iters, err := resolved.MatchQuery(core.IndexNameDefault, core.StringQueryKey("bj"))
	if err != nil {
		t.Fatalf("MatchQuery after GC failed: %v", err)
	}
	if len(iters) != 1 || iters[0].Current() != e {
		t.Fatalf("unexpected iterator after GC: %+v", iters)
	}

	if err := closeReader(); err != nil {
		t.Fatal(err)
	}
	if err := closeReader(); err != nil {
		t.Fatalf("idempotent Close failed: %v", err)
	}
	if _, err := resolved.MatchQuery(core.IndexNameDefault, core.StringQueryKey("bj")); !errors.Is(err, ErrReaderClosed) {
		t.Fatalf("expected ErrReaderClosed after Close, got %v", err)
	}

	sr, err := OpenSegmentFile(path, OpenFileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := sr.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := sr.ResolveField("city"); ok {
		t.Fatal("ResolveField must return false after Close")
	}
	if wc := sr.Wildcards(); wc != nil {
		t.Fatalf("Wildcards must return nil after Close, got %v", wc)
	}
}

func TestACBuilderRejectsEmptyAndInvalidUTF8(t *testing.T) {
	b := NewACBuilder(BuilderEnv{})
	if err := b.AddRecord("", []core.EntryID{mkE(1, 1)}); !errors.Is(err, core.ErrEmptyConstraint) {
		t.Fatalf("AddRecord empty expected ErrEmptyConstraint, got %v", err)
	}
	if err := b.AddRecord("\xff", []core.EntryID{mkE(1, 1)}); err == nil {
		t.Fatal("AddRecord invalid UTF-8 should fail")
	}
	if err := b.AddPosting("", PostingRef{Count: 1}); !errors.Is(err, core.ErrEmptyConstraint) {
		t.Fatalf("AddPosting empty expected ErrEmptyConstraint, got %v", err)
	}
	if len(b.refs) != 0 {
		t.Fatalf("failed AddPosting mutated b.refs: %d", len(b.refs))
	}
	if err := b.AddPosting("\xff", PostingRef{Count: 1}); err == nil {
		t.Fatal("AddPosting invalid UTF-8 should fail")
	}
	if len(b.refs) != 0 {
		t.Fatalf("failed AddPosting mutated b.refs: %d", len(b.refs))
	}
}

func FuzzRangeReader(f *testing.F) {
	seed, err := BuildRangeIndex([]Interval{{Lo: -10, Hi: 10, Entry: mkE(1, 1)}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed, int64(0))
	f.Add(encodeRangeIndex([]nodeRecord{{left: 0, right: 0}}, nil, nil, nil), int64(0))
	f.Fuzz(func(t *testing.T, data []byte, q int64) {
		if len(data) > 1<<20 {
			return
		}
		ri, err := NewRangeReader(data)
		if err != nil {
			return
		}
		iters, err := ri.Stab(q)
		if err != nil {
			t.Fatalf("accepted reader failed query: %v", err)
		}
		for _, it := range iters {
			it.SkipTo(core.EndEntryID)
		}
	})
}
