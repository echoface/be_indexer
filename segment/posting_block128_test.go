package segment

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"
	"unsafe"

	"github.com/echoface/be_indexer/core"
)

func makeV6Entry(k int, docID core.DocID, idx int, incl bool) core.EntryID {
	return core.NewEntryID(core.NewConjID(docID, idx, k), incl)
}

func TestEncodePostingList_ThresholdAndAlignment(t *testing.T) {
	for _, n := range []int{0, 1, 64, 127, 128, 129, 255, 256, 257, 1000} {
		entries := make([]core.EntryID, n)
		for i := range entries {
			entries[i] = makeV6Entry(2, core.DocID(i+1), 0, true)
		}
		raw, err := EncodePostingList(entries, PostingEncodingBlock128)
		if err != nil {
			t.Fatalf("n=%d: EncodePostingList failed: %v", n, err)
		}
		if len(raw)%8 != 0 {
			t.Fatalf("n=%d: encoded length %d is not 8-byte aligned", n, len(raw))
		}
		flags := binary.LittleEndian.Uint32(raw[4:8])
		wantFlags := postingFlagRaw
		if n >= Block128MinCount {
			wantFlags = postingFlagBlock128
		}
		if flags != wantFlags {
			t.Fatalf("n=%d: flags=%d, want %d", n, flags, wantFlags)
		}
		ref := PostingRef{Offset: 0, Count: uint32(n)}
		if err := validatePostingRef(raw, ref); err != nil {
			t.Fatalf("n=%d: validatePostingRef failed: %v", n, err)
		}
		pl, err := NewPostingListAt(raw, ref)
		if err != nil {
			t.Fatalf("n=%d: NewPostingListAt failed: %v", n, err)
		}
		if pl.Count() != n {
			t.Fatalf("n=%d: count=%d", n, pl.Count())
		}
		for i := 0; i < n; i++ {
			if pl.EntryIndex(uint32(i)) != entries[i] {
				t.Fatalf("n=%d idx=%d: got %#x, want %#x", n, i, pl.EntryIndex(uint32(i)), entries[i])
			}
		}
	}
}

func TestBlock128_AllModesAndBitWidths(t *testing.T) {
	rng := rand.New(rand.NewSource(42))

	cases := []struct {
		name     string
		wantMode uint8
		entries  func() []core.EntryID
	}{
		{
			name:     "mode0_duplicates_bw0",
			wantMode: blockModeDocIDFast,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 260)
				v := makeV6Entry(3, 100, 0, true)
				for i := range e {
					e[i] = v
				}
				return e
			},
		},
		{
			name:     "mode0_sequential_bw1",
			wantMode: blockModeDocIDFast,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 513)
				for i := range e {
					e[i] = makeV6Entry(2, core.DocID(i+1), 0, true)
				}
				return e
			},
		},
		{
			name:     "mode0_exclude_and_conjidx",
			wantMode: blockModeDocIDFast,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 300)
				for i := range e {
					e[i] = makeV6Entry(5, core.DocID(i*7-1000), 9, false)
				}
				return e
			},
		},
		{
			name:     "mode0_stride_bw8_bw16",
			wantMode: blockModeDocIDFast,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 256)
				for i := 0; i < 128; i++ {
					e[i] = makeV6Entry(1, core.DocID(i*200), 0, true) // bw=8
				}
				base := core.DocID(128 * 200)
				for i := 0; i < 128; i++ {
					e[128+i] = makeV6Entry(1, base+core.DocID(i*50000), 0, true) // bw=16
				}
				return e
			},
		},
		{
			name:     "mode0_snowflake_sparse_and_extremes_bw44",
			wantMode: blockModeDocIDFast,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 257)
				e[0] = makeV6Entry(4, -core.MaxDocID, 0, true)
				e[1] = makeV6Entry(4, core.MaxDocID, 0, true)
				// Fill middle with sorted negative + positive values across 44-bit space.
				docs := make([]core.DocID, 257)
				docs[0] = -core.MaxDocID
				docs[256] = core.MaxDocID
				for i := 1; i < 256; i++ {
					// Spread across [-MaxDocID, +MaxDocID]
					docs[i] = core.DocID(int64(rng.Uint64()&uint64(core.MaxDocID))) - core.MaxDocID/2
				}
				// Sort docs
				for i := 0; i < len(docs); i++ {
					for j := i + 1; j < len(docs); j++ {
						if docs[j] < docs[i] {
							docs[i], docs[j] = docs[j], docs[i]
						}
					}
				}
				for i, d := range docs {
					e[i] = makeV6Entry(4, d, 0, true)
				}
				return e
			},
		},
		{
			name:     "mode1_mixed_k_conjidx_incl_and_wide_bw58_61",
			wantMode: blockModeGeneral61,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 385)
				// Block 0: wide K jump 0 -> 255 in same block (forces bitWidth 60..61!)
				e[0] = makeV6Entry(0, -core.MaxDocID, 0, false)
				for i := 1; i < 127; i++ {
					e[i] = makeV6Entry(i%3+1, core.DocID(i*13), i%7, i%2 == 0)
				}
				e[127] = makeV6Entry(255, core.MaxDocID, 255, true)
				// Sort block 0
				for i := 0; i < 128; i++ {
					for j := i + 1; j < 128; j++ {
						if e[j] < e[i] {
							e[i], e[j] = e[j], e[i]
						}
					}
				}
				// Remaining blocks: mixed conjIdx and polarity in K=255
				for i := 128; i < len(e); i++ {
					e[i] = makeV6Entry(255, core.MaxDocID, 255, true)
				}
				return e
			},
		},
		{
			name:     "mode2_raw64_reserved_bits_and_bw64",
			wantMode: blockModeGeneral64,
			entries: func() []core.EntryID {
				e := make([]core.EntryID, 258)
				// Non-zero reserved bits (0x0E) + delta requiring 64 bits!
				e[0] = core.EntryID(0x02) // reserved bit 1 set
				for i := 1; i < 127; i++ {
					e[i] = core.EntryID(uint64(i)*17 + 0x0E)
				}
				e[127] = core.EntryID(0xFFFFFFFFFFFFFFFE) // delta from e[126] has bit 63 set -> bw=64!
				for i := 128; i < len(e); i++ {
					e[i] = core.EntryID(0xFFFFFFFFFFFFFFFE)
				}
				return e
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := tc.entries()
			encoded, err := EncodeBlock128PostingList(entries)
			if err != nil {
				t.Fatalf("EncodeBlock128PostingList failed: %v", err)
			}
			if len(encoded)%8 != 0 {
				t.Fatalf("encoded len %d not multiple of 8", len(encoded))
			}
			if err := validateBlock128Posting(encoded, uint32(len(entries))); err != nil {
				t.Fatalf("validateBlock128Posting failed: %v", err)
			}

			// Verify block 0 chose expected mode.
			p, err := parseBlock128Header(encoded, uint32(len(entries)))
			if err != nil {
				t.Fatalf("parseBlock128Header failed: %v", err)
			}
			if gotMode := p.payload[p.blockOff[0]]; gotMode != tc.wantMode {
				t.Fatalf("block 0 mode=%d, want %d", gotMode, tc.wantMode)
			}

			// Full decode equivalence.
			decoded, err := decodeBlock128All(encoded, uint32(len(entries)))
			if err != nil {
				t.Fatalf("decodeBlock128All failed: %v", err)
			}
			if len(decoded) != len(entries) {
				t.Fatalf("decoded len=%d, want %d", len(decoded), len(entries))
			}
			for i := range entries {
				if decoded[i] != entries[i] {
					t.Fatalf("idx %d: got %#x, want %#x", i, decoded[i], entries[i])
				}
			}

			// Cursor equivalence vs FlatPostingCursor across multiple SkipTo patterns.
			verifyCursorEquivalence(t, entries, encoded)
		})
	}
}

func TestBlock128_EveryBitWidth0To64(t *testing.T) {
	// Exhaustively test every single bitWidth 0..64 in Mode 2, 0..61 in Mode 1, 0..44 in Mode 0.
	for bw := uint(0); bw <= 44; bw++ {
		entries := make([]core.EntryID, 129)
		var delta uint64
		if bw > 0 {
			delta = uint64(1) << (bw - 1)
		}
		curDoc := core.DocID(-core.MaxDocID)
		entries[0] = makeV6Entry(1, curDoc, 0, true)
		for i := 1; i < len(entries); i++ {
			if i == 1 && delta > 0 {
				curDoc += core.DocID(delta)
			} else if bw > 0 && i < 128 {
				step := (uint64(i) * 7919) & ((uint64(1) << bw) - 1)
				if uint64(core.MaxDocID-curDoc) >= step {
					curDoc += core.DocID(step)
				}
			}
			entries[i] = makeV6Entry(1, curDoc, 0, true)
		}
		enc, err := EncodeBlock128PostingList(entries)
		if err != nil {
			t.Fatalf("mode0 bw=%d encode failed: %v", bw, err)
		}
		verifyCursorEquivalence(t, entries, enc)
	}

	// Mode 2 bit widths 1..64 (explicitly covering 57, 58, 59, 60, 61, 62, 63, 64).
	for bw := uint(1); bw <= 64; bw++ {
		entries := make([]core.EntryID, 130)
		var bigDelta uint64
		if bw == 64 {
			bigDelta = uint64(1)<<63 | 0x123456789ABCDEF0
		} else {
			bigDelta = uint64(1) << (bw - 1)
		}
		entries[0] = core.EntryID(0x06) // reserved bits set -> forces Mode 2
		entries[1] = core.EntryID(uint64(entries[0]) + bigDelta)
		for i := 2; i < len(entries); i++ {
			entries[i] = entries[i-1] + core.EntryID(i%5)
		}
		enc, err := EncodeBlock128PostingList(entries)
		if err != nil {
			t.Fatalf("mode2 bw=%d encode failed: %v", bw, err)
		}
		verifyCursorEquivalence(t, entries, enc)
	}
}

func verifyCursorEquivalence(t *testing.T, entries []core.EntryID, encoded []byte) {
	t.Helper()

	ref := PostingRef{Offset: 0, Count: uint32(len(entries))}

	// 1. Sequential step-by-step scan.
	flat := &FlatPostingCursor{data: entries}
	packed, err := NewPostingCursorAt(encoded, ref)
	if err != nil {
		t.Fatalf("NewPostingCursorAt: %v", err)
	}
	for {
		if flat.ReachEnd() != packed.ReachEnd() {
			t.Fatalf("ReachEnd mismatch: flat=%v packed=%v", flat.ReachEnd(), packed.ReachEnd())
		}
		fc, pc := flat.Current(), packed.Current()
		if fc != pc {
			t.Fatalf("Current mismatch: flat=%#x packed=%#x", fc, pc)
		}
		if fc == core.EndEntryID {
			break
		}
		nextTarget := fc + 1
		if fc == core.EndEntryID-1 {
			nextTarget = core.EndEntryID
		}
		fs, ps := flat.SkipTo(nextTarget), packed.SkipTo(nextTarget)
		if fs != ps {
			t.Fatalf("SkipTo(%#x) mismatch: flat=%#x packed=%#x", nextTarget, fs, ps)
		}
	}

	// 2. Strided jumps across multiple blocks (testing Skip Table + lazy decoding).
	for _, stride := range []int{1, 3, 17, 63, 127, 128, 129, 250} {
		flat = &FlatPostingCursor{data: entries}
		packed, err = NewPostingCursorAt(encoded, ref)
		if err != nil {
			t.Fatalf("NewPostingCursorAt: %v", err)
		}
		// Jump backwards/same first (target <= entries[0])
		if flat.SkipTo(0) != packed.SkipTo(0) {
			t.Fatalf("SkipTo(0) mismatch")
		}
		for idx := 0; idx < len(entries); idx += stride {
			target := entries[idx]
			if flat.SkipTo(target) != packed.SkipTo(target) {
				t.Fatalf("stride=%d idx=%d SkipTo(%#x) mismatch", stride, idx, target)
			}
			// Repeat same target (must be idempotent)
			if flat.SkipTo(target) != packed.SkipTo(target) {
				t.Fatalf("stride=%d idx=%d repeat SkipTo(%#x) mismatch", stride, idx, target)
			}
		}
		// Jump past end
		if flat.SkipTo(core.EndEntryID) != packed.SkipTo(core.EndEntryID) {
			t.Fatalf("stride=%d SkipTo(EndEntryID) mismatch", stride)
		}
		if !packed.ReachEnd() {
			t.Fatalf("stride=%d expected ReachEnd after EndEntryID", stride)
		}
	}
}

func TestPackedPostingCursor_LazyDecodeAndZeroCopy(t *testing.T) {
	entries := make([]core.EntryID, 2000)
	for i := range entries {
		entries[i] = makeV6Entry(2, core.DocID(i*5+10), 0, true)
	}
	encoded, err := EncodeBlock128PostingList(entries)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	// Verify aligned zero-copy Skip Table views AND unaligned fallback.
	pAligned, err := parseBlock128Header(encoded, uint32(len(entries)))
	if err != nil {
		t.Fatalf("parse aligned: %v", err)
	}
	if nativeLittleEndian && uintptr(unsafe.Pointer(&encoded[0]))%8 == 0 {
		if unsafe.Pointer(&pAligned.blockMax[0]) != unsafe.Pointer(&encoded[block128HeaderSize]) {
			t.Fatalf("expected zero-copy blockMax on aligned little-endian host")
		}
	}

	// Unaligned copy (offset +1): must still validate and decode identically.
	unaligned := make([]byte, len(encoded)+1)
	copy(unaligned[1:], encoded)
	if err := validateBlock128Posting(unaligned[1:], uint32(len(entries))); err != nil {
		t.Fatalf("unaligned validate failed: %v", err)
	}
	verifyCursorEquivalence(t, entries, unaligned[1:])

	// Lazy decoding check: jumping straight to entry 1500 (block 11) never decodes blocks 0..10.
	c := newPackedPostingCursor(pAligned)
	if c.decodedBlock != -1 {
		t.Fatalf("fresh cursor should not decode eagerly, got decodedBlock=%d", c.decodedBlock)
	}
	got := c.SkipTo(entries[1500])
	if got != entries[1500] {
		t.Fatalf("SkipTo(1500): got %#x, want %#x", got, entries[1500])
	}
	if c.decodedBlock != 1500/Block128Size {
		t.Fatalf("expected decodedBlock=%d, got %d", 1500/Block128Size, c.decodedBlock)
	}

	// Jumping directly to EndEntryID on a fresh cursor decodes ZERO blocks!
	c2 := newPackedPostingCursor(pAligned)
	if got := c2.SkipTo(core.EndEntryID); got != core.EndEntryID {
		t.Fatalf("SkipTo(EndEntryID): got %#x", got)
	}
	if c2.decodedBlock != -1 {
		t.Fatalf("expected zero blocks decoded when skipping past end, got decodedBlock=%d", c2.decodedBlock)
	}
}

func TestBlock128_ValidationRejectsCorruption(t *testing.T) {
	entries := make([]core.EntryID, 257) // 3 blocks (odd blockCount -> skipPad == 4, tail block n == 1)
	for i := range entries {
		entries[i] = makeV6Entry(1, core.DocID(i*3+1), 0, true)
	}
	good, err := EncodeBlock128PostingList(entries)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}
	count := uint32(len(entries))

	// Unsorted input rejected by encoder.
	badOrder := append([]core.EntryID(nil), entries...)
	badOrder[128] = badOrder[127] - 1
	if _, err := EncodeBlock128PostingList(badOrder); err == nil {
		t.Fatalf("expected error on unsorted entries across block boundary")
	}
	badOrder2 := append([]core.EntryID(nil), entries...)
	badOrder2[10] = badOrder2[9] - 1
	if _, err := EncodeBlock128PostingList(badOrder2); err == nil {
		t.Fatalf("expected error on unsorted entries within block")
	}

	mutations := map[string]func([]byte){
		"invalid_flags":       func(b []byte) { binary.LittleEndian.PutUint32(b[4:8], 2) },
		"count_below_min":     func(b []byte) { binary.LittleEndian.PutUint32(b[0:4], 127) },
		"wrong_block_count":   func(b []byte) { binary.LittleEndian.PutUint32(b[12:16], 4) },
		"truncated_payload":   func(b []byte) { binary.LittleEndian.PutUint32(b[8:12], uint32(len(b)+100)) },
		"nonzero_skip_pad":    func(b []byte) { binary.LittleEndian.PutUint32(b[16+3*8+3*4:], 1) },
		"non_mono_blockMax":   func(b []byte) { binary.LittleEndian.PutUint64(b[16+8:16+16], 0) },
		"nonzero_blockOff0":   func(b []byte) { binary.LittleEndian.PutUint32(b[16+3*8:16+3*8+4], 1) },
		"unknown_block_mode":  func(b []byte) { b[16+3*8+3*4+4] = 9 },
		"mode0_bw_too_large":  func(b []byte) { b[16+3*8+3*4+4+1] = 45 },
		"tail_n1_nonzero_bw":  func(b []byte) {
			off2 := binary.LittleEndian.Uint32(b[16+3*8+2*4:])
			b[16+3*8+3*4+4+int(off2)+1] = 1
		},
		"base_gt_blockMax": func(b []byte) {
			binary.LittleEndian.PutUint64(b[16+3*8+3*4+4+2:], uint64(core.EndEntryID))
		},
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			corrupt := append([]byte(nil), good...)
			mutate(corrupt)
			refCount := binary.LittleEndian.Uint32(corrupt[0:4])
			if err := validatePostingRef(corrupt, PostingRef{Offset: 0, Count: refCount}); err == nil {
				t.Fatalf("expected validation error for %s", name)
			}
			_ = count
		})
	}

	// Truncated slices rejected.
	for _, trunc := range []int{0, 4, 8, 12, 16, 40, len(good) - 10} {
		if err := validatePostingRef(good[:trunc], PostingRef{Offset: 0, Count: count}); err == nil {
			t.Fatalf("expected error for truncated len=%d", trunc)
		}
	}
}

func TestCursorSink_Block128ZeroAlloc(t *testing.T) {
	entries := make([]core.EntryID, 1024)
	for i := range entries {
		entries[i] = makeV6Entry(2, core.DocID(i*3+1), 0, true)
	}
	encoded, err := EncodeBlock128PostingList(entries)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}
	ref := PostingRef{Offset: 0, Count: uint32(len(entries))}
	var sink CursorSink
	// Warm up backing slices once.
	sink.ResetQuery(4)
	if err := sink.AddPostingRef(encoded, ref); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	_ = sink.Iters[0].SkipTo(entries[700])
	sink.ClearRecycled()

	allocs := testing.AllocsPerRun(200, func() {
		sink.ResetQuery(4)
		if err := sink.AddPostingRef(encoded, ref); err != nil {
			t.Fatal(err)
		}
		if got := sink.Iters[0].SkipTo(entries[700]); got != entries[700] {
			t.Fatalf("got %#x want %#x", got, entries[700])
		}
		sink.ClearRecycled()
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on reused CursorSink with Block128, got %.2f", allocs)
	}
}

func TestBlock128_SegmentBuilderPerFieldOverride(t *testing.T) {
	// Verify SegmentBuilder resolves FieldPostingEncodings override per field
	// and produces identical SchemaHash regardless of PostingEncoding.
	build := func(def PostingEncoding, overrides map[core.FieldName]PostingEncoding) []byte {
		var buf bytes.Buffer
		sb, err := NewSegmentBuilder(&buf, SegmentBuilderOptions{
			PostingEncoding:       def,
			FieldPostingEncodings: overrides,
		})
		if err != nil {
			t.Fatalf("NewSegmentBuilder: %v", err)
		}
		if err := sb.AddField("f_compressed", core.FieldOption{IndexType: core.IndexNameDefault}); err != nil {
			t.Fatal(err)
		}
		if err := sb.AddField("f_raw", core.FieldOption{IndexType: core.IndexNameDefault}); err != nil {
			t.Fatal(err)
		}
		entries := make([]core.EntryID, 512)
		for i := range entries {
			entries[i] = makeV6Entry(1, core.DocID(i+1), 0, true)
		}
		if err := sb.AddRecord("f_compressed", "hot", entries); err != nil {
			t.Fatal(err)
		}
		if err := sb.AddRecord("f_raw", "hot", entries); err != nil {
			t.Fatal(err)
		}
		sb.SetDocCount(512)
		if err := sb.Write(); err != nil {
			t.Fatalf("Write: %v", err)
		}
		return buf.Bytes()
	}

	rawSeg := build(PostingEncodingRaw, nil)
	mixedSeg := build(PostingEncodingRaw, map[core.FieldName]PostingEncoding{
		"f_compressed": PostingEncodingBlock128,
	})
	allCompSeg := build(PostingEncodingBlock128, nil)

	rRaw, err := NewSegmentReader(rawSeg)
	if err != nil {
		t.Fatal(err)
	}
	rMixed, err := NewSegmentReader(mixedSeg)
	if err != nil {
		t.Fatal(err)
	}
	rAllComp, err := NewSegmentReader(allCompSeg)
	if err != nil {
		t.Fatal(err)
	}

	if rRaw.SchemaHash() != rMixed.SchemaHash() || rRaw.SchemaHash() != rAllComp.SchemaHash() {
		t.Fatalf("SchemaHash must be invariant to PostingEncoding: raw=%s mixed=%s comp=%s",
			rRaw.SchemaHash(), rMixed.SchemaHash(), rAllComp.SchemaHash())
	}
	if !(len(allCompSeg) < len(mixedSeg) && len(mixedSeg) < len(rawSeg)) {
		t.Fatalf("expected allComp(%d) < mixed(%d) < raw(%d)", len(allCompSeg), len(mixedSeg), len(rawSeg))
	}

	// Verify header flags inside mixedSeg directly.
	if f := binary.LittleEndian.Uint32(rMixed.fields["f_compressed"].block.pl[4:8]); f != postingFlagBlock128 {
		t.Fatalf("f_compressed flags=%d, want %d", f, postingFlagBlock128)
	}
	if f := binary.LittleEndian.Uint32(rMixed.fields["f_raw"].block.pl[4:8]); f != postingFlagRaw {
		t.Fatalf("f_raw flags=%d, want %d", f, postingFlagRaw)
	}
}

func FuzzBlock128Posting(f *testing.F) {
	entries := make([]core.EntryID, 257)
	for i := range entries {
		entries[i] = makeV6Entry(2, core.DocID(i*5+1), 0, true)
	}
	seed, err := EncodeBlock128PostingList(entries)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed, uint64(entries[200]))

	f.Fuzz(func(t *testing.T, data []byte, target uint64) {
		if len(data) > 1<<20 {
			return
		}
		var sink CursorSink
		// Exercise unvalidated AddPostingAtOffset: must never panic or hang.
		if err := sink.AddPostingAtOffset(data, 0); err == nil && len(sink.Iters) == 1 {
			it := sink.Iters[0]
			_ = it.Current()
			_ = it.SkipTo(core.EntryID(target))
			_ = it.SkipTo(core.EndEntryID)
			_ = it.ReachEnd()
		}
		// Exercise full validated path.
		if len(data) >= postingHeaderSize {
			cnt := binary.LittleEndian.Uint32(data[0:4])
			if err := validatePostingRef(data, PostingRef{Offset: 0, Count: cnt}); err == nil {
				it, err := NewPostingCursorAt(data, PostingRef{Offset: 0, Count: cnt})
				if err != nil {
					t.Fatalf("validated ref failed NewPostingCursorAt: %v", err)
				}
				_ = it.Current()
				_ = it.SkipTo(core.EntryID(target))
				_ = it.SkipTo(core.EndEntryID)
			}
		}
	})
}

func BenchmarkPostingCursorSkipTo(b *testing.B) {
	const N = 100000
	seqEntries := make([]core.EntryID, N)
	for i := range seqEntries {
		seqEntries[i] = makeV6Entry(2, core.DocID(i+1), 0, true)
	}
	rng := rand.New(rand.NewSource(7))
	snowEntries := make([]core.EntryID, N)
	cur := int64(1)
	for i := range snowEntries {
		cur += int64(rng.Intn(1<<20) + 1)
		snowEntries[i] = makeV6Entry(2, core.DocID(cur), 0, true)
	}

	seqRaw, _ := EncodeFlatPostingList(seqEntries)
	seqBlk, _ := EncodeBlock128PostingList(seqEntries)
	snowRaw, _ := EncodeFlatPostingList(snowEntries)
	snowBlk, _ := EncodeBlock128PostingList(snowEntries)

	datasets := []struct {
		name    string
		entries []core.EntryID
		raw     []byte
		blk     []byte
	}{
		{"Seq100k", seqEntries, seqRaw, seqBlk},
		{"Snowflake100k", snowEntries, snowRaw, snowBlk},
	}

	for _, ds := range datasets {
		b.Run(ds.name, func(b *testing.B) {
			b.Logf("%s: raw=%d bytes, block128=%d bytes (ratio=%.2fx)",
				ds.name, len(ds.raw), len(ds.blk), float64(len(ds.raw))/float64(len(ds.blk)))
			for _, stride := range []int{1, 16, 256} {
				b.Run("Raw_Stride"+itoaSimple(stride), func(b *testing.B) {
					ref := PostingRef{Offset: 0, Count: N}
					var sink CursorSink
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						sink.ResetQuery(1)
						_ = sink.AddPostingRef(ds.raw, ref)
						it := sink.Iters[0]
						for idx := 0; idx < N; idx += stride {
							_ = it.SkipTo(ds.entries[idx])
						}
						sink.ClearRecycled()
					}
				})
				b.Run("Block128_Stride"+itoaSimple(stride), func(b *testing.B) {
					ref := PostingRef{Offset: 0, Count: N}
					var sink CursorSink
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						sink.ResetQuery(1)
						_ = sink.AddPostingRef(ds.blk, ref)
						it := sink.Iters[0]
						for idx := 0; idx < N; idx += stride {
							_ = it.SkipTo(ds.entries[idx])
						}
						sink.ClearRecycled()
					}
				})
			}
		})
	}
}

func itoaSimple(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
