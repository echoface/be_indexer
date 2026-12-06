package core

import (
	"fmt"
)

const (
	MaxDocID = 0x7FFFFFFFFFF

	// biasedDocIDMask covers the 44-bit order-preserving biased DocID space:
	// [-MaxDocID, +MaxDocID] maps bijectively to [0, 2*MaxDocID] = [0, 0xFFFFFFFFFFE].
	biasedDocIDMask uint64 = (1 << 44) - 1

	// EndEntryID marks an exhausted cursor and sorts after every valid entry.
	EndEntryID EntryID = 0xFFFFFFFFFFFFFFFF
)

type (
	// ConjID identifies a conjunction by (K, DocID, index) in Segment v6 layout:
	// [ reserved(4bit) | K(8bit) | biasedDocID(44bit) | index(8bit) ]
	//
	// Placing biasedDocID above index groups all conjunctions of the same document
	// contiguously within each K-group and orders them strictly by ascending signed DocID.
	ConjID uint64

	// EntryID is a sorting key for a conjunction and its Include/Exclude polarity.
	// The same key can occur in different posting lists; it does not encode a term.
	// [ K(8bit) | biasedDocID(44bit) | index(8bit) | reserved(3bit) | incl(1bit) ]
	EntryID uint64

	// Entries is a sortable slice of EntryIDs.
	Entries []EntryID
)

func ValidDocID(id DocID) bool {
	return (id <= MaxDocID) && (id >= -MaxDocID)
}

func ValidIdxOrSize(v int) bool {
	return v >= 0 && v < 256
}

// BiasedDocID maps a valid signed DocID in [-MaxDocID, +MaxDocID] into an
// order-preserving 44-bit unsigned integer in [0, 2*MaxDocID].
func BiasedDocID(id DocID) uint64 {
	return uint64(int64(id) + MaxDocID)
}

// UnbiasDocID reverses BiasedDocID.
func UnbiasDocID(biased uint64) DocID {
	return DocID(int64(biased&biasedDocIDMask) - MaxDocID)
}

// NewConjID encodes a document, conjunction index, and Include count (size = K).
// [ reserved(4bit) | K(8bit) | biasedDocID(44bit) | index(8bit) ]
func NewConjID(docID DocID, index, size int) ConjID {
	if !ValidDocID(docID) || !ValidIdxOrSize(index) || !ValidIdxOrSize(size) {
		panic(fmt.Errorf("id overflow, id:%d, idx:%d size:%d", docID, index, size))
	}
	return ConjID((uint64(size) << 52) | (BiasedDocID(docID) << 8) | uint64(index))
}

// IncludeCount decodes K from bits 52-59, without reading the original rule.
func (id ConjID) IncludeCount() int {
	return int((id >> 52) & 0xFF)
}

func (id ConjID) Index() int {
	return int(id & 0xFF)
}

func (id ConjID) DocID() DocID {
	return UnbiasDocID(uint64(id) >> 8)
}

func (id ConjID) String() string {
	return fmt.Sprintf("<%d,%d,%d>", id.DocID(), id.Index(), id.IncludeCount())
}

// NewEntryID encodes an EntryID from ConjID and Include/Exclude polarity.
// [ K(8bit) | biasedDocID(44bit) | index(8bit) | reserved(3bit) | incl(1bit) ]
func NewEntryID(id ConjID, incl bool) EntryID {
	if !incl {
		return EntryID(id << 4)
	}
	return EntryID((id << 4) | 0x01)
}

func (entry EntryID) IsExclude() bool {
	return entry&0x01 == 0
}

func (entry EntryID) IsInclude() bool {
	return entry&0x01 > 0
}

// ConjID removes the reserved bits and Include/Exclude bit to recover the ID.
func (entry EntryID) ConjID() ConjID {
	return ConjID(entry >> 4)
}

// IsEnd reports whether entry is the exhausted-cursor sentinel.
func (entry EntryID) IsEnd() bool {
	return entry == EndEntryID
}

func (entry EntryID) DocString() string {
	if entry.IsEnd() {
		return "nil"
	}
	return fmt.Sprintf("%d#%d", entry.ConjID().DocID(), entry&0x01)
}

// Len Entries sort API
func (s Entries) Len() int           { return len(s) }
func (s Entries) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }
func (s Entries) Less(i, j int) bool { return s[i] < s[j] }

func (s Entries) DocString() []string {
	res := make([]string, 0, len(s))
	for _, eid := range s {
		res = append(res, eid.DocString())
	}
	return res
}

// KStartEntryID returns the minimum EntryID for a given conjunction size K.
// All EntryIDs with size K fall in [KStartEntryID(K), KStartEntryID(K+1)).
func KStartEntryID(k int) EntryID {
	return EntryID(uint64(k) << 56)
}

// DocStartEntryID returns the minimum EntryID for (k, docID) across all
// conjunction indexes (index=0, Exclude).
func DocStartEntryID(k int, docID DocID) EntryID {
	return EntryID((uint64(k) << 56) | (BiasedDocID(docID) << 12))
}

// DocNextEntryID returns the smallest EntryID strictly after EVERY conjunction
// (index 0..255, Exclude and Include) of docID within K-group k.
// Because max biasedDocID is 0xFFFFFFFFFFE, biased+1 <= 0xFFFFFFFFFFF never
// overflows into K and is always strictly less than EndEntryID.
func DocNextEntryID(k int, docID DocID) EntryID {
	return EntryID((uint64(k) << 56) | ((BiasedDocID(docID) + 1) << 12))
}
