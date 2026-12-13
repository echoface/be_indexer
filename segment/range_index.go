package segment

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"unsafe"

	"github.com/echoface/be_indexer/v2/core"
)

// RangeIndex is the zero-copy memory-mappable container behind the "ext_range"
// field type (Segment v6, magic "BEIRNG3\0").
//
// Binary layout (all little-endian, naturally 8-byte aligned throughout):
//
//	[magic       "BEIRNG3\0" (8B)]       // offset 0
//	[nodeCount   uint32]                 // offset 8
//	[pointCount  uint32]                 // offset 12
//	[nodes       nodeRecord × nodeCount] // offset 16 (8B aligned), 24B each:
//	  [split     int64]  (+0)
//	  [postOff   uint64] (+8)   // posting offset+1 into posting region; 0 = empty
//	  [left      int32]  (+16)  // dense child id, -1 if leaf
//	  [right     int32]  (+20)  // dense child id, -1 if leaf
//	[pointKeys   int64  × pointCount]    // 8B aligned, strictly ascending
//	[pointOff    uint64 × pointCount]    // 8B aligned, posting offset+1
//	[posting region: concatenated 8-byte aligned FlatPostingList blocks]
//
// On aligned little-endian hosts, nodes, pointKeys, pointOff, and postings are
// borrowed directly from the mapped bytes with zero heap allocation on open.
type RangeIndex struct {
	nodeCount uint32
	nodes     []nodeRecord

	pointKeys []int64
	pointOff  []uint64

	postings []byte
}

const rangeNodeRecordSize = 24

var rangeMagic = []byte("BEIRNG3\x00")

type nodeRecord struct {
	split   int64
	postOff uint64
	left    int32
	right   int32
}

const rangeNodeDirectMapSafe = unsafe.Sizeof(nodeRecord{}) == rangeNodeRecordSize &&
	unsafe.Offsetof(nodeRecord{}.split) == 0 &&
	unsafe.Offsetof(nodeRecord{}.postOff) == 8 &&
	unsafe.Offsetof(nodeRecord{}.left) == 16 &&
	unsafe.Offsetof(nodeRecord{}.right) == 20

// Interval is a closed integer interval [Lo, Hi] tagged with an EntryID.
// Lo == Hi denotes an equality (point) interval; Lo < Hi a true range.
type Interval struct {
	Lo    int64
	Hi    int64
	Entry core.EntryID
}

// --- build side ---

type rangeBuilder struct {
	bounds []int64
	nodes  []buildNode
	pairs  []nodePair
}

type nodePair struct {
	node int32
	eid  core.EntryID
}

type buildNode struct {
	lo, hi int64
	left   int32
	right  int32
	split  int64
}

func buildElementaryBounds(points []int64) []int64 {
	bounds := make([]int64, 0, 2*len(points)+1)
	bounds = append(bounds, math.MinInt64)
	for i, p := range points {
		if p != bounds[len(bounds)-1] {
			bounds = append(bounds, p)
		}
		if i+1 < len(points) {
			if p+1 <= points[i+1]-1 {
				bounds = append(bounds, p+1)
			}
		} else if p != math.MaxInt64 {
			bounds = append(bounds, p+1)
		}
	}
	return bounds
}

func leafCovers(bounds []int64, idx int) (int64, int64) {
	lo := bounds[idx]
	if idx+1 < len(bounds) {
		return lo, bounds[idx+1] - 1
	}
	return lo, math.MaxInt64
}

func (b *rangeBuilder) buildTree(l, r int) int32 {
	id := int32(len(b.nodes))
	lo, _ := leafCovers(b.bounds, l)
	_, hi := leafCovers(b.bounds, r)
	b.nodes = append(b.nodes, buildNode{lo: lo, hi: hi, left: -1, right: -1})
	if l == r {
		return id
	}
	mid := (l + r) / 2
	_, splitVal := leafCovers(b.bounds, mid)
	left := b.buildTree(l, mid)
	right := b.buildTree(mid+1, r)
	b.nodes[id].left = left
	b.nodes[id].right = right
	b.nodes[id].split = splitVal
	return id
}

func (b *rangeBuilder) insert(id int32, vlo, vhi int64, eid core.EntryID) {
	n := &b.nodes[id]
	if vhi < n.lo || n.hi < vlo {
		return
	}
	if vlo <= n.lo && n.hi <= vhi {
		b.pairs = append(b.pairs, nodePair{node: id, eid: eid})
		return
	}
	if n.left < 0 {
		return
	}
	left, right := n.left, n.right
	b.insert(left, vlo, vhi, eid)
	b.insert(right, vlo, vhi, eid)
}

type postingEmitter struct {
	encoding PostingEncoding
	region   []byte
}

func (pe *postingEmitter) emit(entries []core.EntryID) (uint64, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	if pad := (8 - len(pe.region)%8) % 8; pad != 0 {
		pe.region = append(pe.region, make([]byte, pad)...)
	}
	off := uint64(len(pe.region))
	pl, err := EncodePostingList(entries, pe.encoding)
	if err != nil {
		return 0, err
	}
	pe.region = append(pe.region, pl...)
	return off + 1, nil
}

// buildRangeTreeNodes builds the segment tree over true ranges (Lo < Hi) and
// appends node postings into emitter.
func buildRangeTreeNodes(ranges []Interval, ptSet map[int64]struct{}, emitter *postingEmitter) ([]nodeRecord, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	points := make([]int64, 0, len(ptSet))
	for p := range ptSet {
		points = append(points, p)
	}
	sort.Slice(points, func(i, j int) bool { return points[i] < points[j] })

	b := &rangeBuilder{bounds: buildElementaryBounds(points)}
	b.buildTree(0, len(b.bounds)-1)
	for _, iv := range ranges {
		b.insert(0, iv.Lo, iv.Hi, iv.Entry)
	}

	sort.Slice(b.pairs, func(x, y int) bool {
		if b.pairs[x].node != b.pairs[y].node {
			return b.pairs[x].node < b.pairs[y].node
		}
		return b.pairs[x].eid < b.pairs[y].eid
	})

	nodes := make([]nodeRecord, len(b.nodes))
	for i := range b.nodes {
		bn := &b.nodes[i]
		nodes[i] = nodeRecord{split: bn.split, left: bn.left, right: bn.right}
	}
	var run []core.EntryID
	for i := 0; i < len(b.pairs); {
		node := b.pairs[i].node
		j := i
		for j < len(b.pairs) && b.pairs[j].node == node {
			j++
		}
		run = run[:0]
		for k := i; k < j; k++ {
			run = append(run, b.pairs[k].eid)
		}
		off, err := emitter.emit(run)
		if err != nil {
			return nil, err
		}
		nodes[node].postOff = off
		i = j
	}
	return nodes, nil
}

// BuildRangeIndex serializes intervals into a RangeIndex v6 (BEIRNG3) byte block
// using PostingEncodingRaw.
func BuildRangeIndex(intervals []Interval) ([]byte, error) {
	return BuildRangeIndexWithEncoding(intervals, PostingEncodingRaw)
}

// BuildRangeIndexWithEncoding serializes intervals into a RangeIndex v6 (BEIRNG3)
// byte block using the specified PostingEncoding for node and point postings.
func BuildRangeIndexWithEncoding(intervals []Interval, encoding PostingEncoding) ([]byte, error) {
	if !encoding.Valid() {
		return nil, fmt.Errorf("invalid posting encoding: %v", encoding)
	}
	if len(intervals) == 0 {
		return encodeRangeIndex(nil, nil, nil, nil), nil
	}

	pointEntries := make(map[int64][]core.EntryID)
	var ranges []Interval
	ptSet := make(map[int64]struct{})
	for _, iv := range intervals {
		if iv.Lo > iv.Hi {
			return nil, fmt.Errorf("invalid interval [%d,%d]", iv.Lo, iv.Hi)
		}
		if iv.Lo == iv.Hi {
			pointEntries[iv.Lo] = append(pointEntries[iv.Lo], iv.Entry)
			continue
		}
		ranges = append(ranges, iv)
		ptSet[iv.Lo] = struct{}{}
		ptSet[iv.Hi] = struct{}{}
	}

	emitter := &postingEmitter{encoding: encoding}

	pointKeys := make([]int64, 0, len(pointEntries))
	for k := range pointEntries {
		pointKeys = append(pointKeys, k)
	}
	sort.Slice(pointKeys, func(i, j int) bool { return pointKeys[i] < pointKeys[j] })
	pointOff := make([]uint64, len(pointKeys))
	for i, k := range pointKeys {
		eids := pointEntries[k]
		sort.Slice(eids, func(x, y int) bool { return eids[x] < eids[y] })
		off, err := emitter.emit(eids)
		if err != nil {
			return nil, err
		}
		pointOff[i] = off
	}

	nodes, err := buildRangeTreeNodes(ranges, ptSet, emitter)
	if err != nil {
		return nil, err
	}

	return encodeRangeIndex(nodes, pointKeys, pointOff, emitter.region), nil
}

func encodeRangeIndex(nodes []nodeRecord, pointKeys []int64, pointOff []uint64, postingRegion []byte) []byte {
	nodeCount := uint32(len(nodes))
	pointCount := uint32(len(pointKeys))

	const headerSize = 16
	nodesSize := int(nodeCount) * rangeNodeRecordSize
	pointsSize := int(pointCount) * 16 // keys (int64) + offsets (uint64) -> always 8B aligned
	prefix := headerSize + nodesSize + pointsSize

	buf := make([]byte, prefix+len(postingRegion))
	copy(buf[0:8], rangeMagic)
	binary.LittleEndian.PutUint32(buf[8:12], nodeCount)
	binary.LittleEndian.PutUint32(buf[12:16], pointCount)

	off := headerSize
	for _, n := range nodes {
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(n.split))
		binary.LittleEndian.PutUint64(buf[off+8:off+16], n.postOff)
		binary.LittleEndian.PutUint32(buf[off+16:off+20], uint32(n.left))
		binary.LittleEndian.PutUint32(buf[off+20:off+24], uint32(n.right))
		off += rangeNodeRecordSize
	}
	for _, k := range pointKeys {
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(k))
		off += 8
	}
	for _, o := range pointOff {
		binary.LittleEndian.PutUint64(buf[off:off+8], o)
		off += 8
	}
	copy(buf[prefix:], postingRegion)
	return buf
}

func mapRangeNodes(raw []byte, count uint32, littleEndian bool) []nodeRecord {
	if count == 0 {
		return nil
	}
	if littleEndian && rangeNodeDirectMapSafe {
		ptr := unsafe.Pointer(&raw[0])
		if uintptr(ptr)%8 == 0 {
			return unsafe.Slice((*nodeRecord)(ptr), int(count))
		}
	}
	nodes := make([]nodeRecord, count)
	for i := range nodes {
		off := i * rangeNodeRecordSize
		nodes[i] = nodeRecord{
			split:   int64(binary.LittleEndian.Uint64(raw[off : off+8])),
			postOff: binary.LittleEndian.Uint64(raw[off+8 : off+16]),
			left:    int32(binary.LittleEndian.Uint32(raw[off+16 : off+20])),
			right:   int32(binary.LittleEndian.Uint32(raw[off+20 : off+24])),
		}
	}
	return nodes
}

// NewRangeReader maps and validates a serialized RangeIndex v6 (BEIRNG3) block.
func NewRangeReader(b []byte) (*RangeIndex, error) {
	if len(b) < 16 {
		return nil, fmt.Errorf("truncated range index header")
	}
	if string(b[0:8]) != string(rangeMagic) {
		return nil, fmt.Errorf("invalid range index magic")
	}
	nodeCount := binary.LittleEndian.Uint32(b[8:12])
	pointCount := binary.LittleEndian.Uint32(b[12:16])
	if nodeCount == 0 && pointCount == 0 {
		if len(b) != 16 {
			return nil, fmt.Errorf("invalid empty range index")
		}
		return &RangeIndex{}, nil
	}

	const headerSize = 16
	nodesBytes := uint64(nodeCount) * rangeNodeRecordSize
	pointKeyBytes := uint64(pointCount) * 8
	pointOffBytes := uint64(pointCount) * 8
	prefixSize := uint64(headerSize) + nodesBytes + pointKeyBytes + pointOffBytes
	if uint64(len(b)) < prefixSize {
		return nil, fmt.Errorf("truncated range index body")
	}

	off := headerSize
	var nodes []nodeRecord
	if nodeCount > 0 {
		end := off + int(nodesBytes)
		nodes = mapRangeNodes(b[off:end], nodeCount, nativeLittleEndian)
		off = end
	}

	var pointKeys []int64
	var pointOff []uint64
	if pointCount > 0 {
		keysEnd := off + int(pointKeyBytes)
		pointKeys = mapLittleEndian[int64](b[off:keysEnd], pointCount, nativeLittleEndian)
		off = keysEnd
		offsEnd := off + int(pointOffBytes)
		pointOff = mapLittleEndian[uint64](b[off:offsEnd], pointCount, nativeLittleEndian)
		off = offsEnd
	}

	ri := &RangeIndex{
		nodeCount: nodeCount,
		nodes:     nodes,
		pointKeys: pointKeys,
		pointOff:  pointOff,
		postings:  b[off:],
	}
	if err := ri.validate(); err != nil {
		return nil, err
	}
	return ri, nil
}

func (ri *RangeIndex) findPoint(q int64) uint64 {
	lo, hi := 0, len(ri.pointKeys)-1
	for lo <= hi {
		mid := int(uint(lo+hi) >> 1)
		k := ri.pointKeys[mid]
		if k == q {
			return ri.pointOff[mid]
		}
		if k < q {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return 0
}

// StabInto emits posting cursors for every interval covering q directly into sink.
func (ri *RangeIndex) StabInto(sink *CursorSink, q int64) error {
	if off := ri.findPoint(q); off != 0 {
		if err := sink.AddPostingAtOffset(ri.postings, off-1); err != nil {
			return err
		}
	}

	if ri.nodeCount > 0 {
		id := int32(0)
		for id >= 0 {
			n := &ri.nodes[id]
			if off := n.postOff; off != 0 {
				if err := sink.AddPostingAtOffset(ri.postings, off-1); err != nil {
					return err
				}
			}
			if n.left < 0 {
				break
			}
			if q <= n.split {
				id = n.left
			} else {
				id = n.right
			}
		}
	}
	return nil
}

// Stab returns posting iterators for every interval that contains q.
func (ri *RangeIndex) Stab(q int64) ([]core.PostingIterator, error) {
	var sink CursorSink
	if err := ri.StabInto(&sink, q); err != nil {
		return nil, err
	}
	return sink.Iters, nil
}

// MatchQuery implements IndexReader by performing a zero-allocation stabbing query.
func (ri *RangeIndex) MatchQuery(ctx *BlockContext, _ core.FieldName, query core.QueryKey) error {
	if query.Kind != core.QueryKeyInt64 {
		return fmt.Errorf("range container expects int64 query, got %T", query.Value())
	}
	return ri.StabInto(ctx.Sink, query.Int)
}

func rangeRecordMatcher(record any, query core.QueryKey) (bool, string, error) {
	if query.Kind != core.QueryKeyInt64 {
		return false, "", fmt.Errorf("range container expects int64 query, got %T", query.Value())
	}
	rr, ok := record.(core.RangeRecord)
	if !ok {
		return false, "", fmt.Errorf("range container expects core.RangeRecord, got %T", record)
	}
	if rr.Lo > rr.Hi {
		return false, "", fmt.Errorf("ext_range: invalid interval [%d,%d]", rr.Lo, rr.Hi)
	}
	if rr.Lo <= query.Int && query.Int <= rr.Hi {
		if rr.Lo == rr.Hi {
			return true, fmt.Sprintf("point %d == %d", query.Int, rr.Lo), nil
		}
		return true, fmt.Sprintf("point %d in [%d,%d]", query.Int, rr.Lo, rr.Hi), nil
	}
	return false, "", nil
}

func init() {
	RegisterIndex(core.IndexNameExtendRange, IndexDef{
		Reader: func(b []byte) (IndexReader, error) {
			return NewRangeReader(b)
		},
		Builder: func(env BuilderEnv) IndexBuilder { return NewRangeBuilder(env) },
		Match:   rangeRecordMatcher,
	})
}
