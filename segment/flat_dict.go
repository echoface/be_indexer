package segment

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"unsafe"
)

// FlatDict is a zero-copy memory-mappable term dictionary mapping each term to a
// PostingRef (posting list offset + entry count).
//
// Layout (8-byte aligned inside Segment v6):
//
//	[Count          (uint32)]
//	[TermDataOffset (uint32)] - byte offset where the term string area begins
//	repeated Count times (starting at offset 8 -> 8-byte aligned!), sorted by term:
//	  [KeyOffset     (uint32)]   - byte offset of the term string within the block
//	  [PostingCount  (uint32)]   - number of EntryIDs in this term's posting list
//	  [PostingOffset (uint64)]   - block-relative offset of the posting list header
//	[TermData string bytes ...]
//
// On aligned little-endian hosts, items are borrowed directly from the mapped
// byte slice via unsafe.Slice (zero heap allocation on open). Big-endian or
// unaligned inputs decode explicitly into an owned slice.
type FlatDict struct {
	b     []byte
	count uint32
	items []dictItem
}

const flatDictHeaderSize = 8 // Count(4) + TermDataOffset(4)
const flatDictItemSize = 16  // KeyOffset(4) + PostingCount(4) + PostingOffset(8)

type dictItem struct {
	keyOffset    uint32
	postingCount uint32
	postingOff   uint64
}

const dictItemDirectMapSafe = unsafe.Sizeof(dictItem{}) == flatDictItemSize &&
	unsafe.Offsetof(dictItem{}.keyOffset) == 0 &&
	unsafe.Offsetof(dictItem{}.postingCount) == 4 &&
	unsafe.Offsetof(dictItem{}.postingOff) == 8

// EncodeFlatDict serializes a term -> PostingRef map into the FlatDict layout.
func EncodeFlatDict(dict map[string]PostingRef) ([]byte, error) {
	keys := make([]string, 0, len(dict))
	for k := range dict {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	count, err := checkedU32(len(keys), "flat dict term count")
	if err != nil {
		return nil, err
	}
	itemsAreaSize := int(count) * flatDictItemSize

	stringsSize := 0
	for _, k := range keys {
		stringsSize += len(k)
	}

	if _, err := checkedU32(flatDictHeaderSize+itemsAreaSize+stringsSize, "flat dict block size"); err != nil {
		return nil, err
	}

	buf := make([]byte, flatDictHeaderSize+itemsAreaSize+stringsSize)
	binary.LittleEndian.PutUint32(buf[0:4], count)

	termDataOffset := uint32(flatDictHeaderSize + itemsAreaSize)
	binary.LittleEndian.PutUint32(buf[4:8], termDataOffset)

	curStringOffset := termDataOffset
	for i, key := range keys {
		ref := dict[key]
		itemOffset := flatDictHeaderSize + i*flatDictItemSize
		binary.LittleEndian.PutUint32(buf[itemOffset:itemOffset+4], curStringOffset)
		binary.LittleEndian.PutUint32(buf[itemOffset+4:itemOffset+8], ref.Count)
		binary.LittleEndian.PutUint64(buf[itemOffset+8:itemOffset+16], ref.Offset)

		copy(buf[curStringOffset:], key)
		curStringOffset += uint32(len(key))
	}

	return buf, nil
}

func mapDictItems(raw []byte, count uint32, littleEndian bool) []dictItem {
	if count == 0 {
		return nil
	}
	if littleEndian && dictItemDirectMapSafe {
		ptr := unsafe.Pointer(&raw[0])
		if uintptr(ptr)%8 == 0 {
			return unsafe.Slice((*dictItem)(ptr), int(count))
		}
	}
	items := make([]dictItem, count)
	for i := 0; i < int(count); i++ {
		off := i * flatDictItemSize
		items[i] = dictItem{
			keyOffset:    binary.LittleEndian.Uint32(raw[off : off+4]),
			postingCount: binary.LittleEndian.Uint32(raw[off+4 : off+8]),
			postingOff:   binary.LittleEndian.Uint64(raw[off+8 : off+16]),
		}
	}
	return items
}

// NewFlatDict maps and validates a FlatDict block.
func NewFlatDict(b []byte) (*FlatDict, error) {
	if len(b) < flatDictHeaderSize {
		return nil, fmt.Errorf("truncated flat dict header")
	}

	count := binary.LittleEndian.Uint32(b[0:4])
	termDataOffset := binary.LittleEndian.Uint32(b[4:8])
	expectedMinLen := flatDictHeaderSize + uint64(count)*flatDictItemSize
	if uint64(len(b)) < expectedMinLen || uint64(termDataOffset) != expectedMinLen {
		return nil, fmt.Errorf("truncated flat dict data")
	}
	if uint64(len(b)) > uint64(^uint32(0)) || (count == 0 && len(b) != flatDictHeaderSize) {
		return nil, fmt.Errorf("invalid flat dict block size")
	}

	items := mapDictItems(b[flatDictHeaderSize:expectedMinLen], count, nativeLittleEndian)
	for i := range items {
		start := items[i].keyOffset
		if start < termDataOffset || uint64(start) > uint64(len(b)) || (i == 0 && start != termDataOffset) {
			return nil, fmt.Errorf("invalid flat dict key offset at item %d", i)
		}
		if i > 0 && start < items[i-1].keyOffset {
			return nil, fmt.Errorf("flat dict key offsets are not ordered")
		}
	}
	for i := 1; i < len(items); i++ {
		end := uint32(len(b))
		if i+1 < len(items) {
			end = items[i+1].keyOffset
		}
		if bytes.Compare(b[items[i-1].keyOffset:items[i].keyOffset], b[items[i].keyOffset:end]) >= 0 {
			return nil, fmt.Errorf("flat dict keys must be strictly increasing")
		}
	}

	return &FlatDict{
		b:     b,
		count: count,
		items: items,
	}, nil
}

// FindString looks up term without allocating a []byte copy even for long terms.
func (d *FlatDict) FindString(term string) (PostingRef, bool) {
	if len(term) == 0 {
		return d.Find(nil)
	}
	return d.Find(unsafe.Slice(unsafe.StringData(term), len(term)))
}

// Find returns the PostingRef for the given term, or false if not found.
func (d *FlatDict) Find(term []byte) (PostingRef, bool) {
	if d.count == 0 {
		return PostingRef{}, false
	}

	left := 0
	right := int(d.count) - 1

	for left <= right {
		mid := left + (right-left)/2
		item := d.items[mid]

		keyStart := item.keyOffset
		keyEnd := uint32(len(d.b))
		if mid < int(d.count)-1 {
			keyEnd = d.items[mid+1].keyOffset
		}

		if keyStart > keyEnd || keyEnd > uint32(len(d.b)) {
			return PostingRef{}, false
		}

		keyBytes := d.b[keyStart:keyEnd]
		cmp := bytes.Compare(keyBytes, term)
		if cmp == 0 {
			return PostingRef{Offset: item.postingOff, Count: item.postingCount}, true
		} else if cmp < 0 {
			left = mid + 1
		} else {
			right = mid - 1
		}
	}

	return PostingRef{}, false
}
