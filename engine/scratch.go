package engine

import (
	"sync"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

// retrieveScratch holds every query-scoped buffer used by one retrieval.
// A single pool recycles them across queries; slice capacities are preserved
// while references are cleared before returning to the pool.
type retrieveScratch struct {
	encoded  []encodedField
	queries  []parser.EncodedQuery // backing array for all encoded fields
	sink     segment.CursorSink    // pooled FlatPostingCursor arena + per-field iters
	blockCtx segment.BlockContext  // reused across all MatchQueryInto calls (0 heap alloc)
	cursors  *core.FieldCursors
}

var scratchPool = sync.Pool{
	New: func() any { return new(retrieveScratch) },
}

func pickScratch() *retrieveScratch {
	return scratchPool.Get().(*retrieveScratch)
}

// release clears all pointer/interface slots up to capacity so a pooled scratch
// never pins caller objects or mmap views after a query finishes.
func (s *retrieveScratch) release() {
	clear(s.encoded[:cap(s.encoded)])
	clear(s.queries[:cap(s.queries)])
	s.encoded, s.queries = s.encoded[:0], s.queries[:0]
	s.blockCtx.PostingBlock = nil
	s.blockCtx.Sink = nil
	s.sink.ClearRecycled()
	if s.cursors != nil {
		s.cursors.ClearRecycled()
	}
	scratchPool.Put(s)
}

func (s *retrieveScratch) getEncoded(hint int) []encodedField {
	if cap(s.encoded) < hint {
		s.encoded = make([]encodedField, 0, hint)
	}
	return s.encoded[:0]
}

func (s *retrieveScratch) getCursors(hint int) *core.FieldCursors {
	if s.cursors == nil {
		s.cursors = core.NewFieldCursors(hint)
	}
	s.cursors.Reset(hint)
	return s.cursors
}
