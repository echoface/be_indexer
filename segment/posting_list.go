package segment

import (
	"encoding/binary"
	"fmt"

	"github.com/echoface/be_indexer/core"
)

// FlatPostingList represents a memory-mapped array of EntryIDs.
//
// Common 8-byte aligned posting header (Segment v6):
//
//	[Count (uint32)]
//	[Flags (uint32)]       // 0 = Raw LE64, 1 = Block128 (see posting_block128.go)
//
// Raw layout (Flags == 0):
//
//	[EntryID_0 (uint64)]
//	[EntryID_1 (uint64)]
//	...
const postingHeaderSize = 8

// PostingRef locates a posting list inside a posting block: Offset is the byte
// offset of the list's header within the block, Count is the number of EntryIDs.
type PostingRef struct {
	Offset uint64
	Count  uint32
}

type FlatPostingList struct {
	count uint32
	data  []core.EntryID
}

// NewPostingListAt maps a referenced posting list after checking bounds, count
// agreement, and encoding invariants. Raw aligned little-endian input is borrowed
// without copying; Block128 lists are materialized into a FlatPostingList.
// On the hot query path, prefer BlockContext.EmitPostingRef / CursorSink so
// Block128 lists use lazy zero-allocation PackedPostingCursor decoding.
func NewPostingListAt(block []byte, ref PostingRef) (*FlatPostingList, error) {
	if err := ValidatePostingRef(block, ref); err != nil {
		return nil, err
	}
	flags := binary.LittleEndian.Uint32(block[ref.Offset+4 : ref.Offset+8])
	if flags == postingFlagBlock128 {
		data, err := decodeBlock128All(block[ref.Offset:], ref.Count)
		if err != nil {
			return nil, err
		}
		return &FlatPostingList{count: ref.Count, data: data}, nil
	}
	start := ref.Offset + postingHeaderSize
	data := mapEntryIDs(block[start:start+uint64(ref.Count)*8], ref.Count)
	return &FlatPostingList{count: ref.Count, data: data}, nil
}

// NewPostingCursorAt returns a PostingIterator for ref, using a zero-copy
// FlatPostingCursor for Raw postings and a lazy PackedPostingCursor for Block128.
func NewPostingCursorAt(block []byte, ref PostingRef) (core.PostingIterator, error) {
	if err := ValidatePostingRef(block, ref); err != nil {
		return nil, err
	}
	flags := binary.LittleEndian.Uint32(block[ref.Offset+4 : ref.Offset+8])
	if flags == postingFlagBlock128 {
		p, err := parseBlock128Header(block[ref.Offset:], ref.Count)
		if err != nil {
			return nil, err
		}
		c := newPackedPostingCursor(p)
		return &c, nil
	}
	start := ref.Offset + postingHeaderSize
	data := mapEntryIDs(block[start:start+uint64(ref.Count)*8], ref.Count)
	return &FlatPostingCursor{data: data}, nil
}

// NewFlatPostingList creates a FlatPostingList from a raw byte slice.
func NewFlatPostingList(b []byte) (*FlatPostingList, error) {
	if len(b) < postingHeaderSize {
		return nil, fmt.Errorf("invalid flat posting list size: %d", len(b))
	}
	count := binary.LittleEndian.Uint32(b[0:4])
	expectedLen := postingHeaderSize + uint64(count)*8
	if uint64(len(b)) < expectedLen {
		return nil, fmt.Errorf("truncated posting list: expected %d bytes, got %d", expectedLen, len(b))
	}
	if binary.LittleEndian.Uint32(b[4:8]) != 0 {
		return nil, fmt.Errorf("invalid posting padding")
	}

	data := mapEntryIDs(b[postingHeaderSize:expectedLen], count)
	return &FlatPostingList{
		count: count,
		data:  data,
	}, nil
}

// mapEntryIDs returns a []core.EntryID view over raw. It uses a zero-copy
// unsafe mapping on little-endian hosts when the backing memory is 8-byte aligned,
// and falls back to explicit little-endian decoding otherwise.
func mapEntryIDs(raw []byte, count uint32) []core.EntryID {
	return mapLittleEndian[core.EntryID](raw, count, nativeLittleEndian)
}

// ValidatePostingRef verifies a cross-block reference without scanning EntryIDs.
// Supports both Raw (flags=0) and Block128 (flags=1) posting lists.
// Custom containers implementing segment.IndexValidator should call this for
// every PostingRef stored inside their index blocks.
func ValidatePostingRef(block []byte, ref PostingRef) error {
	if ref.Offset > uint64(len(block)) || uint64(len(block))-ref.Offset < postingHeaderSize {
		return fmt.Errorf("posting ref out of range: offset=%d count=%d block=%d", ref.Offset, ref.Count, len(block))
	}
	header := block[ref.Offset : ref.Offset+postingHeaderSize]
	if binary.LittleEndian.Uint32(header[:4]) != ref.Count {
		return fmt.Errorf("posting ref count mismatch at offset %d", ref.Offset)
	}
	switch flags := binary.LittleEndian.Uint32(header[4:8]); flags {
	case postingFlagRaw:
		if uint64(len(block))-ref.Offset < postingHeaderSize+uint64(ref.Count)*8 {
			return fmt.Errorf("posting ref out of range: offset=%d count=%d block=%d", ref.Offset, ref.Count, len(block))
		}
		return nil
	case postingFlagBlock128:
		return validateBlock128Posting(block[ref.Offset:], ref.Count)
	default:
		return fmt.Errorf("invalid posting flags %d at offset %d", flags, ref.Offset)
	}
}

// NewPostingCursor creates an iterator over the mapped posting list.
func (pl *FlatPostingList) NewPostingCursor() core.PostingIterator {
	return &FlatPostingCursor{
		data: pl.data,
		idx:  0,
	}
}

// EncodeFlatPostingList serializes a slice of EntryIDs into flat bytes.
func EncodeFlatPostingList(entries []core.EntryID) ([]byte, error) {
	if len(entries) > MaxPostingCount {
		return nil, fmt.Errorf("posting list too large: %d entries exceeds uint32 count limit %d", len(entries), MaxPostingCount)
	}
	maxInt := int(^uint(0) >> 1)
	if len(entries) > (maxInt-postingHeaderSize)/8 {
		return nil, fmt.Errorf("posting list too large: %d entries exceeds addressable buffer size", len(entries))
	}
	count := uint32(len(entries))
	buf := make([]byte, postingHeaderSize+len(entries)*8)
	binary.LittleEndian.PutUint32(buf[0:4], count)
	for i, e := range entries {
		off := postingHeaderSize + i*8
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(e))
	}
	return buf, nil
}

// FlatPostingCursor is a compact, value-embeddable PostingIterator over an
// aligned []core.EntryID slice (mmap view or decoded slice). Embedding it inside
// CursorSink avoids per-lookup heap allocations for FlatPostingList and cursor wrappers.
type FlatPostingCursor struct {
	data []core.EntryID
	idx  uint32
}

func (c *FlatPostingCursor) Current() core.EntryID {
	if int(c.idx) >= len(c.data) {
		return core.EndEntryID
	}
	return c.data[c.idx]
}

func (c *FlatPostingCursor) SkipTo(target core.EntryID) core.EntryID {
	n := uint32(len(c.data))
	if c.idx >= n {
		return core.EndEntryID
	}

	// Galloping search: exponential probe for sequential-dominant patterns.
	if c.data[c.idx] >= target {
		return c.data[c.idx]
	}

	lo := c.idx + 1
	hi := lo
	var step uint32 = 1
	for hi < n && c.data[hi] < target {
		lo = hi + 1
		step *= 2
		hi = c.idx + step
	}
	if hi >= n {
		hi = n - 1
	}

	// Semi-open [lo, hi+1) binary search — safe from uint32 underflow.
	left := lo
	right := hi + 1
	for left < right {
		mid := left + (right-left)/2
		if c.data[mid] < target {
			left = mid + 1
		} else {
			right = mid
		}
	}

	c.idx = left
	if c.idx >= n {
		return core.EndEntryID
	}
	return c.data[c.idx]
}

func (c *FlatPostingCursor) ReachEnd() bool {
	return int(c.idx) >= len(c.data)
}

// CursorSink collects PostingIterators across container lookups during a single
// query while pooling FlatPostingCursor and PackedPostingCursor backing slots
// so steady-state lookups allocate zero heap objects.
type CursorSink struct {
	Iters  []core.PostingIterator
	flats  []FlatPostingCursor
	packed []PackedPostingCursor
}

// ResetField prepares Iters for the next field while keeping flats/packed intact
// for previously collected fields in the same query.
func (s *CursorSink) ResetField(hint int) {
	if cap(s.Iters) < hint {
		s.Iters = make([]core.PostingIterator, 0, hint)
		return
	}
	s.Iters = s.Iters[:0]
}

// ResetQuery resets the sink for a new query while preserving slice capacities.
func (s *CursorSink) ResetQuery(flatHint int) {
	s.Iters = s.Iters[:0]
	if cap(s.flats) < flatHint {
		s.flats = make([]FlatPostingCursor, 0, flatHint)
	} else {
		s.flats = s.flats[:0]
	}
	s.packed = s.packed[:0]
}

// ClearRecycled clears every pointer-bearing slot up to capacity so a pooled
// sink never pins mmap slices or custom iterators after a query finishes.
func (s *CursorSink) ClearRecycled() {
	clear(s.Iters[:cap(s.Iters)])
	s.Iters = s.Iters[:0]
	clear(s.flats[:cap(s.flats)])
	s.flats = s.flats[:0]
	full := s.packed[:cap(s.packed)]
	for i := range full {
		full[i].blockMax = nil
		full[i].blockOff = nil
		full[i].payload = nil
	}
	s.packed = s.packed[:0]
}

// AddEntries appends a zero-allocation FlatPostingCursor over entries.
func (s *CursorSink) AddEntries(entries []core.EntryID) {
	if len(entries) == 0 {
		return
	}
	idx := len(s.flats)
	s.flats = append(s.flats, FlatPostingCursor{data: entries})
	s.Iters = append(s.Iters, &s.flats[idx])
}

func (s *CursorSink) addBlock128(raw []byte, expectedCount uint32) error {
	p, err := parseBlock128Header(raw, expectedCount)
	if err != nil {
		return err
	}
	idx := len(s.packed)
	s.packed = append(s.packed, newPackedPostingCursor(p))
	s.Iters = append(s.Iters, &s.packed[idx])
	return nil
}

// AddIterator appends an arbitrary custom PostingIterator.
func (s *CursorSink) AddIterator(it core.PostingIterator) {
	if it != nil {
		s.Iters = append(s.Iters, it)
	}
}

// AddPostingRef maps a validated PostingRef into block and appends a pooled
// cursor (FlatPostingCursor for Raw, PackedPostingCursor for Block128).
// Bounds and header flags are always verified; full structural invariants are
// proven at SegmentReader open time via IndexValidator.
func (s *CursorSink) AddPostingRef(block []byte, ref PostingRef) error {
	if ref.Count == 0 {
		return nil
	}
	if ref.Offset > uint64(len(block)) || uint64(len(block))-ref.Offset < postingHeaderSize {
		return fmt.Errorf("posting ref out of range: offset=%d count=%d block=%d", ref.Offset, ref.Count, len(block))
	}
	flags := binary.LittleEndian.Uint32(block[ref.Offset+4 : ref.Offset+8])
	switch flags {
	case postingFlagRaw:
		need := postingHeaderSize + uint64(ref.Count)*8
		if uint64(len(block))-ref.Offset < need {
			return fmt.Errorf("posting ref out of range: offset=%d count=%d block=%d", ref.Offset, ref.Count, len(block))
		}
		start := ref.Offset + postingHeaderSize
		entries := mapEntryIDs(block[start:start+uint64(ref.Count)*8], ref.Count)
		s.AddEntries(entries)
		return nil
	case postingFlagBlock128:
		return s.addBlock128(block[ref.Offset:], ref.Count)
	default:
		return fmt.Errorf("invalid posting flags %d at offset %d", flags, ref.Offset)
	}
}

// AddPostingAtOffset reads the posting header at offset inside block and appends
// a pooled cursor (FlatPostingCursor for Raw, PackedPostingCursor for Block128).
// Used by containers that store only offsets (e.g. FST, Range).
func (s *CursorSink) AddPostingAtOffset(block []byte, offset uint64) error {
	if offset > uint64(len(block)) || uint64(len(block))-offset < postingHeaderSize {
		return fmt.Errorf("posting offset out of range: offset=%d block=%d", offset, len(block))
	}
	count := binary.LittleEndian.Uint32(block[offset : offset+4])
	if count == 0 {
		return nil
	}
	flags := binary.LittleEndian.Uint32(block[offset+4 : offset+8])
	switch flags {
	case postingFlagRaw:
		need := postingHeaderSize + uint64(count)*8
		if uint64(len(block))-offset < need {
			return fmt.Errorf("truncated posting list at offset %d: expected %d bytes", offset, need)
		}
		start := offset + postingHeaderSize
		entries := mapEntryIDs(block[start:start+uint64(count)*8], count)
		s.AddEntries(entries)
		return nil
	case postingFlagBlock128:
		return s.addBlock128(block[offset:], count)
	default:
		return fmt.Errorf("invalid posting flags %d at offset %d", flags, offset)
	}
}

// CountUint32 returns the number of EntryIDs in this posting list as uint32.
func (pl *FlatPostingList) CountUint32() uint32 { return pl.count }

// Count returns the number of EntryIDs as int.
func (pl *FlatPostingList) Count() int { return int(pl.count) }

// EntryIndex returns the i-th EntryID. Caller must ensure i < int(pl.count).
func (pl *FlatPostingList) EntryIndex(i uint32) core.EntryID { return pl.data[i] }
