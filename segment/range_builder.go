package segment

import (
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/echoface/be_indexer/v2/core"
)

// RangeBuilder accumulates interval entries via SortedPostingMerger and builds
// a RangeIndex v6 (BEIRNG3) block at Build time.
//
// Because encodeIntervalKey orders keys by ascending (lo, hi), MergeIter yields
// point intervals (lo == hi) in strictly ascending lo order with all EntryIDs
// already grouped. Build emits point postings directly during the merge stream
// without materializing a pointEntries map or copying points into []Interval.
type RangeBuilder struct {
	merger   *SortedPostingMerger
	encoding PostingEncoding
}

func NewRangeBuilder(env BuilderEnv) IndexBuilder {
	return &RangeBuilder{
		merger:   NewSortedPostingMergerFromEnv(env),
		encoding: env.PostingEncoding,
	}
}

func (b *RangeBuilder) AddRecord(record any, entries []core.EntryID) error {
	rr, ok := record.(core.RangeRecord)
	if !ok {
		return fmt.Errorf("ext_range: expected core.RangeRecord, got %T", record)
	}
	if rr.Lo > rr.Hi {
		return fmt.Errorf("ext_range: invalid interval [%d,%d]", rr.Lo, rr.Hi)
	}
	key := encodeIntervalKey(rr.Lo, rr.Hi)
	return b.merger.Add(key, entries)
}

func (b *RangeBuilder) Build(bw BlockWriter) error {
	it, err := b.merger.MergeIter()
	if err != nil {
		return err
	}
	defer it.Close()

	emitter := &postingEmitter{encoding: b.encoding}
	var pointKeys []int64
	var pointOff []uint64
	var ranges []Interval
	ptSet := make(map[int64]struct{})
	hasAny := false

	for it.Next() {
		rec := it.Record()
		if len(rec.Entries) == 0 {
			continue
		}
		hasAny = true
		lo, hi := decodeIntervalKey(rec.Key)
		if lo == hi {
			sort.Slice(rec.Entries, func(i, j int) bool { return rec.Entries[i] < rec.Entries[j] })
			off, err := emitter.emit(rec.Entries)
			if err != nil {
				return err
			}
			pointKeys = append(pointKeys, lo)
			pointOff = append(pointOff, off)
			continue
		}
		ptSet[lo] = struct{}{}
		ptSet[hi] = struct{}{}
		for _, eid := range rec.Entries {
			ranges = append(ranges, Interval{Lo: lo, Hi: hi, Entry: eid})
		}
	}
	if err := it.Err(); err != nil {
		return err
	}
	if !hasAny {
		return nil
	}

	nodes, err := buildRangeTreeNodes(ranges, ptSet, emitter)
	if err != nil {
		return err
	}
	data := encodeRangeIndex(nodes, pointKeys, pointOff, emitter.region)
	if len(data) == 0 {
		return nil
	}
	return bw.WriteBlock(core.IndexNameExtendRange, data)
}

func encodeIntervalKey(lo, hi int64) []byte {
	var buf [16]byte
	binary.BigEndian.PutUint64(buf[0:8], uint64(lo)^(1<<63))
	binary.BigEndian.PutUint64(buf[8:16], uint64(hi)^(1<<63))
	return buf[:]
}

func decodeIntervalKey(k []byte) (lo, hi int64) {
	lo = int64(binary.BigEndian.Uint64(k[0:8]) ^ (1 << 63))
	hi = int64(binary.BigEndian.Uint64(k[8:16]) ^ (1 << 63))
	return lo, hi
}
