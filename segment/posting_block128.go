package segment

import (
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/echoface/be_indexer/core"
)

// PostingEncoding selects the physical encoding for posting lists written during
// segment construction. It is purely a build-time physical storage choice and is
// NOT part of core.Schema or SchemaHash: readers decode each posting list
// automatically from its per-posting 8-byte header flags.
type PostingEncoding uint8

const (
	// PostingEncodingRaw writes uncompressed 8-byte little-endian EntryID arrays
	// (header flags = 0). The zero value preserves explicit opt-in semantics.
	PostingEncodingRaw PostingEncoding = iota

	// PostingEncodingBlock128 compresses posting lists with length >= Block128MinCount
	// (128) into 128-entry bit-packed delta blocks with a zero-copy Skip Table
	// (header flags = 1). Lists shorter than Block128MinCount automatically fall
	// back to Raw so short lists incur zero header/skip-table overhead.
	PostingEncodingBlock128
)

// Valid reports whether e is a recognized PostingEncoding value.
func (e PostingEncoding) Valid() bool {
	return e == PostingEncodingRaw || e == PostingEncodingBlock128
}

// String returns a human-readable encoding name.
func (e PostingEncoding) String() string {
	switch e {
	case PostingEncodingRaw:
		return "raw"
	case PostingEncodingBlock128:
		return "block128"
	default:
		return fmt.Sprintf("PostingEncoding(%d)", uint8(e))
	}
}

const (
	// Block128Size is the fixed maximum number of EntryIDs per compressed block.
	Block128Size = 128
	// Block128MinCount is the minimum posting list length compressed by Block128.
	// Shorter posting lists are written as Raw LE64 even when Block128 is enabled.
	Block128MinCount = 128

	postingFlagRaw      uint32 = 0
	postingFlagBlock128 uint32 = 1

	block128HeaderSize      = 16 // count(4) + flags(4) + payloadSize(4) + blockCount(4)
	block128BlockHeaderSize = 10 // mode(1) + bitWidth(1) + baseEntryID(8)

	// Block delta modes inside a Block128 payload:
	//   - blockModeDocIDFast: all entries share K (bits 56..63) and low 12 bits
	//     (conjIndex, reserved, incl); deltas are 44-bit biasedDocID differences.
	//   - blockModeGeneral61: all entries have v6 reserved bits (bits 1..3) == 0;
	//     deltas are 61-bit packed differences (drops the 3 zero reserved bits).
	//   - blockModeGeneral64: arbitrary sorted uint64 EntryID deltas (lossless fallback).
	blockModeDocIDFast uint8 = 0
	blockModeGeneral61 uint8 = 1
	blockModeGeneral64 uint8 = 2

	v6ReservedBitsMask uint64 = 0x0E
	v6Low12Mask        uint64 = 0xFFF
)

// EncodePostingList serializes a sorted slice of EntryIDs using encoding.
// Lists with len(entries) < Block128MinCount always use Raw encoding.
func EncodePostingList(entries []core.EntryID, encoding PostingEncoding) ([]byte, error) {
	if !encoding.Valid() {
		return nil, fmt.Errorf("invalid posting encoding: %v", encoding)
	}
	if encoding == PostingEncodingRaw || len(entries) < Block128MinCount {
		return EncodeFlatPostingList(entries)
	}
	return EncodeBlock128PostingList(entries)
}

// EncodeBlock128PostingList serializes a sorted posting list of at least
// Block128MinCount entries into the 8-byte aligned Segment v6 Block128 format:
//
//	[Count       uint32 LE]            (+0)
//	[Flags=1     uint32 LE]            (+4)
//	[PayloadSize uint32 LE]            (+8)
//	[BlockCount  uint32 LE]            (+12)
//	[blockMax    uint64 LE × B]        (+16, 8B aligned)
//	[blockOff    uint32 LE × B]        (4B aligned)
//	[skipPad     0 or 4 zero bytes]    (aligns payload start to 8B)
//	[payload     PayloadSize bytes]    (concatenated compressed blocks)
//	[tailPad     0..7 zero bytes]      (aligns total length to 8B)
func EncodeBlock128PostingList(entries []core.EntryID) ([]byte, error) {
	if len(entries) < Block128MinCount {
		return nil, fmt.Errorf("block128 requires at least %d entries, got %d", Block128MinCount, len(entries))
	}
	if len(entries) > MaxPostingCount {
		return nil, fmt.Errorf("posting list too large: %d entries exceeds uint32 count limit %d", len(entries), MaxPostingCount)
	}

	count := uint32(len(entries))
	blockCount := (len(entries) + Block128Size - 1) / Block128Size
	blockMax := make([]core.EntryID, blockCount)
	blockOff := make([]uint32, blockCount)

	// Initial guess (~2 bytes/entry for compressed postings) avoids repeated growth.
	payload := make([]byte, 0, len(entries)*2)
	var deltas [Block128Size - 1]uint64

	for b := 0; b < blockCount; b++ {
		start := b * Block128Size
		end := start + Block128Size
		if end > len(entries) {
			end = len(entries)
		}
		block := entries[start:end]
		if b > 0 && block[0] < entries[start-1] {
			return nil, fmt.Errorf("block128: entries must be sorted in ascending order at index %d", start)
		}

		offU32, err := checkedU32(len(payload), "block128 block offset")
		if err != nil {
			return nil, err
		}
		blockOff[b] = offU32
		blockMax[b] = block[len(block)-1]

		payload, err = appendEncodedBlock128(payload, block, &deltas)
		if err != nil {
			return nil, err
		}
	}

	payloadSizeU32, err := checkedU32(len(payload), "block128 payload size")
	if err != nil {
		return nil, err
	}

	blockMaxBytes := uint64(blockCount) * 8
	blockOffBytes := uint64(blockCount) * 4
	skipPad := (uint64(blockCount) & 1) * 4
	payloadStart := uint64(block128HeaderSize) + blockMaxBytes + blockOffBytes + skipPad
	totalUnpadded := payloadStart + uint64(len(payload))
	totalAligned := (totalUnpadded + 7) &^ 7

	maxInt := uint64(int(^uint(0) >> 1))
	if totalAligned > maxInt {
		return nil, fmt.Errorf("block128 posting list too large: %d bytes", totalAligned)
	}

	out := make([]byte, int(totalAligned))
	binary.LittleEndian.PutUint32(out[0:4], count)
	binary.LittleEndian.PutUint32(out[4:8], postingFlagBlock128)
	binary.LittleEndian.PutUint32(out[8:12], payloadSizeU32)
	binary.LittleEndian.PutUint32(out[12:16], uint32(blockCount))

	pos := block128HeaderSize
	for _, mx := range blockMax {
		binary.LittleEndian.PutUint64(out[pos:pos+8], uint64(mx))
		pos += 8
	}
	for _, bo := range blockOff {
		binary.LittleEndian.PutUint32(out[pos:pos+4], bo)
		pos += 4
	}
	pos += int(skipPad)
	copy(out[pos:], payload)
	return out, nil
}

func pack61(e core.EntryID) uint64 {
	u := uint64(e)
	return ((u >> 4) << 1) | (u & 1)
}

func unpack61(v uint64) core.EntryID {
	return core.EntryID(((v >> 1) << 4) | (v & 1))
}

func appendEncodedBlock128(dst []byte, block []core.EntryID, deltas *[Block128Size - 1]uint64) ([]byte, error) {
	n := len(block)
	base := block[0]
	if n == 1 {
		var hdr [block128BlockHeaderSize]byte
		hdr[0] = blockModeDocIDFast
		hdr[1] = 0
		binary.LittleEndian.PutUint64(hdr[2:10], uint64(base))
		return append(dst, hdr[:]...), nil
	}

	baseK := uint64(base) >> 56
	baseLow := uint64(base) & v6Low12Mask
	fastOK := true
	pack61OK := (uint64(base) & v6ReservedBitsMask) == 0

	prev := base
	for i := 1; i < n; i++ {
		cur := block[i]
		if cur < prev {
			return nil, fmt.Errorf("block128: entries must be sorted in ascending order")
		}
		u := uint64(cur)
		if fastOK && ((u>>56) != baseK || (u&v6Low12Mask) != baseLow) {
			fastOK = false
		}
		if pack61OK && (u&v6ReservedBitsMask) != 0 {
			pack61OK = false
		}
		prev = cur
	}

	m := n - 1
	var mode uint8
	var maxDelta uint64
	switch {
	case fastOK:
		mode = blockModeDocIDFast
		for i := 0; i < m; i++ {
			d := (uint64(block[i+1]) - uint64(block[i])) >> 12
			deltas[i] = d
			maxDelta |= d
		}
	case pack61OK:
		mode = blockModeGeneral61
		prevP := pack61(block[0])
		for i := 0; i < m; i++ {
			curP := pack61(block[i+1])
			d := curP - prevP
			deltas[i] = d
			maxDelta |= d
			prevP = curP
		}
	default:
		mode = blockModeGeneral64
		for i := 0; i < m; i++ {
			d := uint64(block[i+1]) - uint64(block[i])
			deltas[i] = d
			maxDelta |= d
		}
	}

	bitWidth := uint8(bits.Len64(maxDelta))
	packedLen := (m*int(bitWidth) + 7) / 8

	oldLen := len(dst)
	dst = append(dst, make([]byte, block128BlockHeaderSize+packedLen)...)
	dst[oldLen] = mode
	dst[oldLen+1] = bitWidth
	binary.LittleEndian.PutUint64(dst[oldLen+2:oldLen+10], uint64(base))

	if packedLen > 0 {
		packDeltas(dst[oldLen+block128BlockHeaderSize:], deltas[:m], uint(bitWidth))
	}
	return dst, nil
}

// packDeltas writes len(deltas) unsigned integers of bitWidth bits each into dst
// (LSB-first little-endian bitstream). Caller ensures len(dst) == (len(deltas)*bitWidth+7)/8.
func packDeltas(dst []byte, deltas []uint64, bitWidth uint) {
	if bitWidth == 0 {
		return
	}
	if bitWidth == 64 {
		for i, d := range deltas {
			binary.LittleEndian.PutUint64(dst[i*8:i*8+8], d)
		}
		return
	}
	var acc uint64
	var bitsInAcc uint
	outPos := 0
	for _, d := range deltas {
		acc |= d << bitsInAcc
		total := bitsInAcc + bitWidth
		if total >= 64 {
			binary.LittleEndian.PutUint64(dst[outPos:outPos+8], acc)
			outPos += 8
			if bitsInAcc == 0 {
				acc = 0
			} else {
				acc = d >> (64 - bitsInAcc)
			}
			bitsInAcc = total - 64
		} else {
			bitsInAcc = total
		}
		for bitsInAcc >= 8 {
			dst[outPos] = byte(acc)
			outPos++
			acc >>= 8
			bitsInAcc -= 8
		}
	}
	if bitsInAcc > 0 {
		dst[outPos] = byte(acc)
	}
}

// parsedBlock128 holds validated zero-copy views into a Block128 posting list.
type parsedBlock128 struct {
	count      uint32
	blockCount uint32
	blockMax   []core.EntryID
	blockOff   []uint32
	payload    []byte
}

// parseBlock128Header validates the 16-byte header and skip-table bounds in O(1)
// without walking individual block headers.
func parseBlock128Header(raw []byte, expectedCount uint32) (parsedBlock128, error) {
	if len(raw) < block128HeaderSize {
		return parsedBlock128{}, fmt.Errorf("truncated block128 header: got %d bytes", len(raw))
	}
	count := binary.LittleEndian.Uint32(raw[0:4])
	flags := binary.LittleEndian.Uint32(raw[4:8])
	if flags != postingFlagBlock128 {
		return parsedBlock128{}, fmt.Errorf("unexpected block128 flags: %d", flags)
	}
	if count != expectedCount {
		return parsedBlock128{}, fmt.Errorf("block128 count mismatch: header=%d ref=%d", count, expectedCount)
	}
	if count < Block128MinCount {
		return parsedBlock128{}, fmt.Errorf("invalid block128 count %d (min %d)", count, Block128MinCount)
	}
	payloadSize := binary.LittleEndian.Uint32(raw[8:12])
	blockCount := binary.LittleEndian.Uint32(raw[12:16])
	wantBlocks := uint32((uint64(count) + Block128Size - 1) / Block128Size)
	if blockCount != wantBlocks {
		return parsedBlock128{}, fmt.Errorf("block128 blockCount mismatch: got %d, want %d", blockCount, wantBlocks)
	}

	blockMaxBytes := uint64(blockCount) * 8
	blockOffBytes := uint64(blockCount) * 4
	skipPad := (uint64(blockCount) & 1) * 4
	payloadStart := uint64(block128HeaderSize) + blockMaxBytes + blockOffBytes + skipPad
	totalUnpadded := payloadStart + uint64(payloadSize)
	if totalUnpadded < payloadStart || uint64(len(raw)) < totalUnpadded {
		return parsedBlock128{}, fmt.Errorf("truncated block128 posting: need %d bytes, have %d", totalUnpadded, len(raw))
	}

	offStart := uint64(block128HeaderSize) + blockMaxBytes
	offEnd := offStart + blockOffBytes
	if skipPad == 4 && binary.LittleEndian.Uint32(raw[offEnd:payloadStart]) != 0 {
		return parsedBlock128{}, fmt.Errorf("invalid block128 skip-table padding")
	}

	blockMax := mapEntryIDs(raw[block128HeaderSize:offStart], blockCount)
	blockOff := mapUint32s(raw[offStart:offEnd], blockCount)
	payload := raw[payloadStart:totalUnpadded]

	return parsedBlock128{
		count:      count,
		blockCount: blockCount,
		blockMax:   blockMax,
		blockOff:   blockOff,
		payload:    payload,
	}, nil
}

// validateBlock128Posting verifies every structural invariant of a Block128
// posting list at SegmentReader open time in O(blockCount) without unpacking deltas.
func validateBlock128Posting(raw []byte, expectedCount uint32) error {
	p, err := parseBlock128Header(raw, expectedCount)
	if err != nil {
		return err
	}
	payloadSize := uint32(len(p.payload))
	nb := int(p.blockCount)
	for b := 0; b < nb; b++ {
		if b > 0 && p.blockMax[b] < p.blockMax[b-1] {
			return fmt.Errorf("block128 blockMax not monotonic at block %d", b)
		}
		start := p.blockOff[b]
		if b == 0 && start != 0 {
			return fmt.Errorf("block128 blockOff[0] must be 0, got %d", start)
		}
		var end uint32
		if b+1 < nb {
			end = p.blockOff[b+1]
		} else {
			end = payloadSize
		}
		if start >= end || end > payloadSize {
			return fmt.Errorf("block128 invalid block bounds at block %d: [%d,%d) payload=%d", b, start, end, payloadSize)
		}
		blockLen := int(end - start)
		if blockLen < block128BlockHeaderSize {
			return fmt.Errorf("block128 truncated block header at block %d: len=%d", b, blockLen)
		}

		blk := p.payload[start:end]
		mode := blk[0]
		bitWidth := blk[1]
		base := core.EntryID(binary.LittleEndian.Uint64(blk[2:10]))

		n := Block128Size
		if b == nb-1 {
			n = int(p.count) - b*Block128Size
		}
		if n == 1 {
			if bitWidth != 0 {
				return fmt.Errorf("block128 single-entry block %d has non-zero bitWidth %d", b, bitWidth)
			}
			if base != p.blockMax[b] {
				return fmt.Errorf("block128 single-entry block %d base/max mismatch", b)
			}
		} else if base > p.blockMax[b] {
			return fmt.Errorf("block128 block %d base exceeds blockMax", b)
		}

		switch mode {
		case blockModeDocIDFast:
			if bitWidth > 44 {
				return fmt.Errorf("block128 block %d mode 0 invalid bitWidth %d", b, bitWidth)
			}
		case blockModeGeneral61:
			if bitWidth > 61 {
				return fmt.Errorf("block128 block %d mode 1 invalid bitWidth %d", b, bitWidth)
			}
		case blockModeGeneral64:
			if bitWidth > 64 {
				return fmt.Errorf("block128 block %d mode 2 invalid bitWidth %d", b, bitWidth)
			}
		default:
			return fmt.Errorf("block128 block %d unknown mode %d", b, mode)
		}

		wantLen := block128BlockHeaderSize + ((n-1)*int(bitWidth)+7)/8
		if blockLen != wantLen {
			return fmt.Errorf("block128 block %d size mismatch: got %d, want %d", b, blockLen, wantLen)
		}
	}
	return nil
}

// decodeBlock128All materializes every EntryID of a validated Block128 posting list.
func decodeBlock128All(raw []byte, expectedCount uint32) ([]core.EntryID, error) {
	if err := validateBlock128Posting(raw, expectedCount); err != nil {
		return nil, err
	}
	p, err := parseBlock128Header(raw, expectedCount)
	if err != nil {
		return nil, err
	}
	out := make([]core.EntryID, expectedCount)
	var buf [Block128Size]core.EntryID
	nb := int(p.blockCount)
	for b := 0; b < nb; b++ {
		n := Block128Size
		if b == nb-1 {
			n = int(expectedCount) - b*Block128Size
		}
		start := p.blockOff[b]
		end := uint32(len(p.payload))
		if b+1 < nb {
			end = p.blockOff[b+1]
		}
		if !decodeBlock128Slice(&buf, p.payload[start:end], n) {
			return nil, fmt.Errorf("block128 decode failed at block %d", b)
		}
		copy(out[b*Block128Size:], buf[:n])
	}
	return out, nil
}

// decodeBlock128Slice unpacks one block (1 <= n <= 128) into dst[:n].
// Returns false on malformed input rather than panicking.
func decodeBlock128Slice(dst *[Block128Size]core.EntryID, blk []byte, n int) bool {
	if n <= 0 || n > Block128Size || len(blk) < block128BlockHeaderSize {
		return false
	}
	mode := blk[0]
	bitWidth := uint(blk[1])
	base := core.EntryID(binary.LittleEndian.Uint64(blk[2:10]))
	src := blk[block128BlockHeaderSize:]

	m := n - 1
	wantBytes := (m*int(bitWidth) + 7) / 8
	if len(src) != wantBytes {
		return false
	}

	switch mode {
	case blockModeDocIDFast:
		if bitWidth > 44 {
			return false
		}
		unpackBlockMode0(dst, base, src, n, bitWidth)
		return true
	case blockModeGeneral61:
		if bitWidth > 61 {
			return false
		}
		unpackBlockMode1(dst, base, src, n, bitWidth)
		return true
	case blockModeGeneral64:
		if bitWidth > 64 {
			return false
		}
		unpackBlockMode2(dst, base, src, n, bitWidth)
		return true
	default:
		return false
	}
}

func unpackBlockMode0(dst *[Block128Size]core.EntryID, base core.EntryID, src []byte, n int, bitWidth uint) {
	dst[0] = base
	if n == 1 {
		return
	}
	cur := uint64(base)
	if bitWidth == 0 {
		for i := 1; i < n; i++ {
			dst[i] = base
		}
		return
	}
	if bitWidth == 1 {
		idx := 1
		for _, b := range src {
			for bit := 0; bit < 8 && idx < n; bit++ {
				cur += uint64((b>>bit)&1) << 12
				dst[idx] = core.EntryID(cur)
				idx++
			}
		}
		return
	}
	if bitWidth == 8 {
		for i := 0; i < n-1; i++ {
			cur += uint64(src[i]) << 12
			dst[i+1] = core.EntryID(cur)
		}
		return
	}
	if bitWidth == 16 {
		for i := 0; i < n-1; i++ {
			cur += uint64(binary.LittleEndian.Uint16(src[i*2:i*2+2])) << 12
			dst[i+1] = core.EntryID(cur)
		}
		return
	}

	// Mode 0 has bitWidth <= 44 <= 57, so every delta fits inside an 8-byte load.
	mask := (uint64(1) << bitWidth) - 1
	bitPos := uint(0)
	limit := len(src)
	i := 1
	for i < n {
		byteOff := int(bitPos >> 3)
		if byteOff+8 > limit {
			break
		}
		delta := (binary.LittleEndian.Uint64(src[byteOff:byteOff+8]) >> (bitPos & 7)) & mask
		cur += delta << 12
		dst[i] = core.EntryID(cur)
		bitPos += bitWidth
		i++
	}
	for i < n {
		byteOff := int(bitPos >> 3)
		var tail [8]byte
		copy(tail[:], src[byteOff:])
		delta := (binary.LittleEndian.Uint64(tail[:]) >> (bitPos & 7)) & mask
		cur += delta << 12
		dst[i] = core.EntryID(cur)
		bitPos += bitWidth
		i++
	}
}

func unpackBlockMode1(dst *[Block128Size]core.EntryID, base core.EntryID, src []byte, n int, bitWidth uint) {
	dst[0] = base
	if n == 1 {
		return
	}
	if bitWidth == 0 {
		for i := 1; i < n; i++ {
			dst[i] = base
		}
		return
	}
	cur := pack61(base)
	mask := (uint64(1) << bitWidth) - 1
	bitPos := uint(0)
	limit := len(src)

	if bitWidth <= 57 {
		i := 1
		for i < n {
			byteOff := int(bitPos >> 3)
			if byteOff+8 > limit {
				break
			}
			delta := (binary.LittleEndian.Uint64(src[byteOff:byteOff+8]) >> (bitPos & 7)) & mask
			cur += delta
			dst[i] = unpack61(cur)
			bitPos += bitWidth
			i++
		}
		for i < n {
			byteOff := int(bitPos >> 3)
			var tail [8]byte
			copy(tail[:], src[byteOff:])
			delta := (binary.LittleEndian.Uint64(tail[:]) >> (bitPos & 7)) & mask
			cur += delta
			dst[i] = unpack61(cur)
			bitPos += bitWidth
			i++
		}
		return
	}

	// 58 <= bitWidth <= 61: a delta may span up to 9 bytes.
	for i := 1; i < n; i++ {
		delta := readWideBits(src, bitPos, bitWidth, mask)
		cur += delta
		dst[i] = unpack61(cur)
		bitPos += bitWidth
	}
}

func unpackBlockMode2(dst *[Block128Size]core.EntryID, base core.EntryID, src []byte, n int, bitWidth uint) {
	dst[0] = base
	if n == 1 {
		return
	}
	cur := uint64(base)
	if bitWidth == 0 {
		for i := 1; i < n; i++ {
			dst[i] = base
		}
		return
	}
	if bitWidth == 64 {
		for i := 0; i < n-1; i++ {
			cur += binary.LittleEndian.Uint64(src[i*8 : i*8+8])
			dst[i+1] = core.EntryID(cur)
		}
		return
	}
	mask := (uint64(1) << bitWidth) - 1
	bitPos := uint(0)
	limit := len(src)
	if bitWidth <= 57 {
		i := 1
		for i < n {
			byteOff := int(bitPos >> 3)
			if byteOff+8 > limit {
				break
			}
			delta := (binary.LittleEndian.Uint64(src[byteOff:byteOff+8]) >> (bitPos & 7)) & mask
			cur += delta
			dst[i] = core.EntryID(cur)
			bitPos += bitWidth
			i++
		}
		for i < n {
			byteOff := int(bitPos >> 3)
			var tail [8]byte
			copy(tail[:], src[byteOff:])
			delta := (binary.LittleEndian.Uint64(tail[:]) >> (bitPos & 7)) & mask
			cur += delta
			dst[i] = core.EntryID(cur)
			bitPos += bitWidth
			i++
		}
		return
	}

	// 58 <= bitWidth <= 63: a delta may span up to 9 bytes.
	for i := 1; i < n; i++ {
		delta := readWideBits(src, bitPos, bitWidth, mask)
		cur += delta
		dst[i] = core.EntryID(cur)
		bitPos += bitWidth
	}
}

func readWideBits(src []byte, bitPos, bitWidth uint, mask uint64) uint64 {
	byteOff := int(bitPos >> 3)
	bitOff := bitPos & 7
	limit := len(src)
	var lo uint64
	if byteOff+8 <= limit {
		lo = binary.LittleEndian.Uint64(src[byteOff : byteOff+8])
	} else {
		var tail [8]byte
		copy(tail[:], src[byteOff:])
		lo = binary.LittleEndian.Uint64(tail[:])
	}
	delta := lo >> bitOff
	if bitOff+bitWidth > 64 {
		var hi byte
		if byteOff+8 < limit {
			hi = src[byteOff+8]
		}
		delta |= uint64(hi) << (64 - bitOff)
	}
	return delta & mask
}

// PackedPostingCursor is a value-embeddable PostingIterator over a Block128
// posting list. It borrows zero-copy views of blockMax/blockOff and lazily
// decodes at most one 128-entry block into its inline buffer when read or
// landed on by SkipTo. Pooled inside CursorSink for zero steady-state allocs.
type PackedPostingCursor struct {
	blockMax     []core.EntryID
	blockOff     []uint32
	payload      []byte
	count        uint32
	curBlock     int
	curIdx       int
	curLen       int
	decodedBlock int
	buf          [Block128Size]core.EntryID
}

func newPackedPostingCursor(p parsedBlock128) PackedPostingCursor {
	return PackedPostingCursor{
		blockMax:     p.blockMax,
		blockOff:     p.blockOff,
		payload:      p.payload,
		count:        p.count,
		curBlock:     0,
		curIdx:       0,
		curLen:       0,
		decodedBlock: -1,
	}
}

func (c *PackedPostingCursor) decodeBlock(b int) {
	nb := len(c.blockMax)
	n := Block128Size
	if b == nb-1 {
		rem := int(c.count) - b*Block128Size
		if rem < n {
			n = rem
		}
	}
	start := c.blockOff[b]
	end := uint32(len(c.payload))
	if b+1 < len(c.blockOff) {
		end = c.blockOff[b+1]
	}
	if n <= 0 || int(start) > len(c.payload) || int(end) > len(c.payload) || start > end ||
		!decodeBlock128Slice(&c.buf, c.payload[start:end], n) {
		c.curBlock = nb
		c.curIdx = 0
		c.curLen = 0
		c.decodedBlock = -1
		return
	}
	c.curLen = n
	c.decodedBlock = b
}

func (c *PackedPostingCursor) Current() core.EntryID {
	if c.curBlock >= len(c.blockMax) {
		return core.EndEntryID
	}
	if c.decodedBlock != c.curBlock {
		c.decodeBlock(c.curBlock)
		if c.curBlock >= len(c.blockMax) || c.curIdx >= c.curLen {
			return core.EndEntryID
		}
	}
	return c.buf[c.curIdx]
}

func (c *PackedPostingCursor) SkipTo(target core.EntryID) core.EntryID {
	nb := len(c.blockMax)
	if c.curBlock >= nb {
		return core.EndEntryID
	}

	// Fast path when current block is already decoded.
	if c.decodedBlock == c.curBlock {
		if c.buf[c.curIdx] >= target {
			return c.buf[c.curIdx]
		}
		if target <= c.buf[c.curLen-1] {
			c.curIdx = gallopEntryID(c.buf[:c.curLen], c.curIdx+1, target)
			return c.buf[c.curIdx]
		}
		c.curBlock++
		c.curIdx = 0
		if c.curBlock >= nb {
			return core.EndEntryID
		}
	}

	// Skip directly over whole blocks via the zero-copy Skip Table without decoding them.
	if c.blockMax[c.curBlock] < target {
		nextBlock := gallopEntryID(c.blockMax, c.curBlock+1, target)
		if nextBlock >= nb {
			c.curBlock = nb
			return core.EndEntryID
		}
		c.curBlock = nextBlock
		c.curIdx = 0
	}

	// Decode the landed block and gallop inside its [128]EntryID buffer.
	// The loop progresses strictly forward so even unvalidated corrupt blockMax
	// metadata can never cause an infinite loop.
	for c.curBlock < nb {
		c.decodeBlock(c.curBlock)
		if c.curBlock >= nb {
			return core.EndEntryID
		}
		if c.buf[0] >= target {
			c.curIdx = 0
			return c.buf[0]
		}
		if target <= c.buf[c.curLen-1] {
			c.curIdx = gallopEntryID(c.buf[:c.curLen], 1, target)
			return c.buf[c.curIdx]
		}
		c.curBlock++
		c.curIdx = 0
	}
	return core.EndEntryID
}

func (c *PackedPostingCursor) ReachEnd() bool {
	return c.curBlock >= len(c.blockMax)
}

// gallopEntryID returns the smallest index in [start, len(data)] with data[idx] >= target.
func gallopEntryID(data []core.EntryID, start int, target core.EntryID) int {
	n := len(data)
	if start >= n {
		return n
	}
	if data[start] >= target {
		return start
	}
	lo := start + 1
	step := 1
	hi := start + step
	for hi < n && data[hi] < target {
		lo = hi + 1
		step <<= 1
		hi = start + step
	}
	if hi >= n {
		hi = n - 1
	}
	left, right := lo, hi+1
	for left < right {
		mid := int(uint(left+right) >> 1)
		if data[mid] < target {
			left = mid + 1
		} else {
			right = mid
		}
	}
	return left
}
