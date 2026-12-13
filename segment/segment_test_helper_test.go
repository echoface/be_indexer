package segment

import (
	"encoding/binary"
	"fmt"

	"github.com/echoface/be_indexer/v2/core"
)

type FlatPostingList struct {
	count uint32
	data  []core.EntryID
}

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
	return &FlatPostingList{count: count, data: data}, nil
}

func (pl *FlatPostingList) NewPostingCursor() core.PostingIterator {
	return &FlatPostingCursor{data: pl.data}
}

func (pl *FlatPostingList) CountUint32() uint32             { return pl.count }
func (pl *FlatPostingList) Count() int                      { return int(pl.count) }
func (pl *FlatPostingList) EntryIndex(i uint32) core.EntryID { return pl.data[i] }

func (sr *SegmentReader) getPostingsByTerm(field core.FieldName, term string) (core.PostingIterator, error) {
	iters, err := sr.indexQuery(field, core.IndexNameDefault, core.StringQueryKey(term))
	if err != nil {
		return nil, err
	}
	if len(iters) == 0 {
		return nil, nil
	}
	return iters[0], nil
}

func (sr *SegmentReader) indexQuery(field core.FieldName, kind string, query core.QueryKey) ([]core.PostingIterator, error) {
	resolved, ok := sr.ResolveField(field)
	if !ok {
		return nil, core.ErrUnknownQueryField
	}
	return resolved.MatchQuery(kind, query)
}

func (sr *SegmentReader) multiPatternSearch(field core.FieldName, text string) ([]core.PostingIterator, error) {
	return sr.indexQuery(field, BlockKindAC, core.StringQueryKey(text))
}

func (sr *SegmentReader) getRangePostings(field core.FieldName, point int64) ([]core.PostingIterator, error) {
	return sr.indexQuery(field, BlockKindRange, core.Int64QueryKey(point))
}
