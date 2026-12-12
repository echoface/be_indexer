package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/internal/scoreprune"
	"github.com/echoface/be_indexer/parser"
	"github.com/echoface/be_indexer/segment"
)

// ErrEngineClosed is returned when querying a BooleanEngine after Close() (or on a nil receiver).
var ErrEngineClosed = errors.New("boolean engine is closed")

// BooleanEngine is a read-only index engine backed by mmap'd Segment v6 readers.
// It is safe for concurrent use across goroutines.
type BooleanEngine struct {
	codec     *parser.SchemaCodec
	fields    map[core.FieldName]*runtimeField
	segments  []*segment.SegmentReader
	liveDocs  *core.DocVisibilityMask
	scores    core.AtomicScoreSource
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// runtimeField binds a compiled predicate encoder to the immutable field view
// of every segment that contains this field. Under additive schema evolution,
// older segments lacking a newly added field are omitted from indexes.
type runtimeField struct {
	codec   parser.FieldCodec
	indexes []*segment.ResolvedField
}

// NewBooleanEngine compiles the schema and creates an engine from pre-built v6
// segments. Runtime schema must be compatible with (equal to or a superset of)
// every segment's schema with identical (IndexType, Encoder) on shared fields.
func NewBooleanEngine(
	schema core.Schema,
	segments []*segment.SegmentReader,
) (*BooleanEngine, error) {
	codec, err := parser.NewSchemaCodec(schema)
	if err != nil {
		return nil, err
	}
	fields := make([]core.SchemaField, 0, len(codec.Fields()))
	for _, fc := range codec.Fields() {
		fields = append(fields, core.SchemaField{Field: fc.Field, Option: fc.Option})
	}
	if err := segment.ValidateFieldOptions(fields); err != nil {
		return nil, err
	}
	for i, seg := range segments {
		if seg == nil {
			return nil, fmt.Errorf("segment[%d] is nil", i)
		}
		if err := core.ValidateSchemaCompatible(seg.Schema(), schema); err != nil {
			return nil, fmt.Errorf("segment[%d] %w", i, err)
		}
	}
	runtimeFields := make(map[core.FieldName]*runtimeField, len(fields))
	for _, fc := range codec.Fields() {
		runtime := &runtimeField{
			codec:   fc,
			indexes: make([]*segment.ResolvedField, 0, len(segments)),
		}
		for _, seg := range segments {
			if index, ok := seg.ResolveField(fc.Field); ok {
				runtime.indexes = append(runtime.indexes, index)
			}
		}
		runtimeFields[fc.Field] = runtime
	}
	return &BooleanEngine{
		codec:    codec,
		fields:   runtimeFields,
		segments: segments,
	}, nil
}

// SetDocVisibilityMask attaches a visibility filter before the engine is published.
// Neither this pointer nor the mask may be modified concurrently with queries.
func (e *BooleanEngine) SetDocVisibilityMask(ld *core.DocVisibilityMask) {
	e.liveDocs = ld
}

// Close releases every underlying segment reader (e.g. unmaps mmap'd files).
// Callers must ensure no in-flight query is still running against this engine.
func (e *BooleanEngine) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		var firstErr error
		for _, seg := range e.segments {
			if err := seg.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		e.closeErr = firstErr
	})
	return e.closeErr
}

// Retrieve returns matched DocIDs as a BitmapDocSet for the given assignments.
func (e *BooleanEngine) Retrieve(
	queries core.Assignments, opts ...core.QueryOption,
) (*core.BitmapDocSet, error) {
	collector := core.PickCollector()
	defer core.PutCollector(collector)
	if err := e.RetrieveWithCollector(queries, collector, opts...); err != nil {
		return nil, err
	}
	return collector.Bitmap().Clone(), nil
}

// RetrieveWithCollector streams matched DocIDs under core.ResultCollector's
// uniqueness and stop contract. The caller owns and resets the collector.
func (e *BooleanEngine) RetrieveWithCollector(
	queries core.Assignments, collector core.ResultCollector, opts ...core.QueryOption,
) error {
	if collector == nil {
		return core.ErrNilResultCollector
	}
	if e == nil || e.closed.Load() {
		return ErrEngineClosed
	}
	ctx := core.NewRetrieveCtx(queries, opts...)
	if ctx.Collector != nil {
		return core.ErrDuplicateResultCollector
	}
	ctx.Collector = prepareCollector(collector)

	scratch := pickScratch()
	defer scratch.release()

	encoded, err := encodeAssignmentsWithFields(&ctx, e.fields, queries, scratch)
	if err != nil {
		return err
	}
	return e.retrieveEncoded(&ctx, encoded, scratch)
}

// retrieveEncoded runs retrieval using already-encoded query values. CompositeEngine
// encodes Assignments once and invokes this across Full and Delta layers.
func (e *BooleanEngine) retrieveEncoded(
	ctx *core.RetrieveContext, encoded []encodedField, scratch *retrieveScratch,
) error {
	if ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return err
		}
	}
	if ctx.Observer != nil {
		ctx.Observer.OnRetrieveStart(ctx)
		defer ctx.Observer.OnRetrieveEnd(ctx)
	}

	fCursors, err := e.initCursors(ctx, encoded, scratch)
	if err != nil {
		return err
	}
	if fCursors.Len() == 0 {
		return nil
	}
	return e.matchConjunctions(ctx, fCursors)
}

// encodedField pairs a query field with its precomputed physical lookup keys.
type encodedField struct {
	field   core.FieldName
	runtime *runtimeField
	queries []parser.EncodedQuery
}

// encodeAssignmentsWithFields translates assignments into physical lookup keys once.
func encodeAssignmentsWithFields(
	ctx *core.RetrieveContext,
	fields map[core.FieldName]*runtimeField,
	queries core.Assignments,
	scratch *retrieveScratch,
) ([]encodedField, error) {
	encoded := scratch.getEncoded(len(queries))
	for field, values := range queries {
		runtime, ok := fields[field]
		if !ok {
			continue
		}
		start := len(scratch.queries)
		var err error
		if appender, ok := runtime.codec.Encoder.(parser.AssignmentAppender); ok {
			scratch.queries, err = appender.AppendAssignment(values, scratch.queries)
		} else {
			var eqs []parser.EncodedQuery
			eqs, err = runtime.codec.Encoder.EncodeAssignment(values)
			if err == nil && len(eqs) > 0 {
				scratch.queries = append(scratch.queries, eqs...)
			}
		}
		if err != nil {
			scratch.queries = scratch.queries[:start]
			if !ctx.SkipInvalidFields {
				return nil, fmt.Errorf("field %s query encode: %w", field, err)
			}
			reportFieldError(ctx.Observer, field, err)
			continue
		}
		if len(scratch.queries) == start {
			continue
		}
		view := scratch.queries[start:len(scratch.queries):len(scratch.queries)]
		encoded = append(encoded, encodedField{field: field, runtime: runtime, queries: view})
	}
	scratch.encoded = encoded
	return encoded, nil
}

func reportFieldError(obs core.RetrieveObserver, field core.FieldName, err error) {
	if obs == nil {
		return
	}
	if fe, ok := obs.(core.FieldErrorObserver); ok {
		fe.OnFieldError(field, err)
	}
}

// matchConjunctions evaluates AND clauses by matching Include entries from K
// distinct fields and rejecting candidates with matching Exclude entries.
//
// In Segment v6, EntryID = [K(8) | biasedDocID(44) | index(8) | flags(4)]:
//   - All conjunctions of a DocID within a K-group sit contiguously in
//     [DocStartEntryID(K, docID), DocNextEntryID(K, docID)).
//   - Hidden documents (liveDocs) and already-matched documents (when obs == nil)
//     skip directly to DocNextEntryID(K, docID) in a single pass.
//   - Exclude hits skip only the vetoed conjunction via AdvanceAllBelow (single Sort).
//   - Context cancellation is checked every 256 iterations; MaxSteps enforces hard bounds.
func (e *BooleanEngine) matchConjunctions(ctx *core.RetrieveContext, fieldCursors *core.FieldCursors) error {
	fieldCursors.Sort()
	obs := ctx.Observer
	goCtx := ctx.Ctx
	maxSteps := ctx.MaxSteps
	competitive, _ := ctx.Collector.(scoreprune.Competitive)
	if ctx.DisableScorePruning {
		competitive = nil
	}

	steps := 0
	for fieldCursors.Len() > 0 {
		if maxSteps > 0 && steps >= maxSteps {
			return core.ErrQueryStepLimitExceeded
		}
		if goCtx != nil && (steps&0xFF) == 0 {
			if err := goCtx.Err(); err != nil {
				return err
			}
		}
		steps++

		eid := fieldCursors.Peek()
		conjID := eid.ConjID()
		stepK := conjID.IncludeCount()
		needMatchCnt := stepK
		if needMatchCnt == 0 {
			needMatchCnt = 1
		}

		if needMatchCnt > fieldCursors.Len() {
			break
		}

		endEID := fieldCursors.PeekAt(needMatchCnt - 1)
		endConjID := endEID.ConjID()
		nextID := core.NewEntryID(endConjID, false)

		if competitive != nil {
			target := core.EntryID(competitive.NextCompetitiveCandidate(scoreprune.Seal{}, uint64(nextID)))
			if !target.IsEnd() {
				// Defensive normalization: a skip target must land on the Exclude slot
				// of a conjunction so Exclude entries are never skipped into Include.
				target = core.NewEntryID(target.ConjID(), false)
			}
			if target > nextID {
				fieldCursors.AdvanceAllBelow(target)
				fieldCursors.RemoveExhausted()
				continue
			}
		}

		if conjID == endConjID {
			docID := conjID.DocID()
			if eid.IsInclude() {
				if e.liveDocs != nil && !e.liveDocs.IsVisible(docID) {
					// Doc-level skip: skip all remaining conjunctions of this hidden doc in stepK.
					fieldCursors.AdvanceAllBelow(core.DocNextEntryID(stepK, docID))
					fieldCursors.RemoveExhausted()
					continue
				}
				if obs != nil {
					obs.OnConjunctionMatch(docID, conjID)
				}
				if ctx.Collector.Add(docID) == core.CollectStop {
					return nil
				}
				if obs == nil {
					// Doc-level skip: docID already collected; skip remaining conjunctions in stepK.
					fieldCursors.AdvanceAllBelow(core.DocNextEntryID(stepK, docID))
					fieldCursors.RemoveExhausted()
					continue
				}
				nextID = core.NewEntryID(conjID, true) + 1
			} else {
				// Exclude hit: veto ONLY this conjunction (other conjunctions of docID may still match).
				if obs != nil {
					obs.OnExcludeSkip(docID)
				}
				nextID = core.NewEntryID(conjID, true) + 1
				fieldCursors.AdvanceAllBelow(nextID)
				fieldCursors.RemoveExhausted()
				continue
			}
		}

		fieldCursors.AdvanceFirst(needMatchCnt, nextID)
		fieldCursors.RemoveExhausted()
	}
	return nil
}

// initCursors builds FieldCursors for all K values in a single pass, using
// scratch.sink to pool FlatPostingCursor backing slots with zero per-hit heap allocs.
func (e *BooleanEngine) initCursors(
	ctx *core.RetrieveContext, encoded []encodedField, scratch *retrieveScratch,
) (*core.FieldCursors, error) {
	obs := ctx.Observer
	fCursors := scratch.getCursors(len(encoded) + 1)
	scratch.sink.ResetQuery(len(e.segments) + len(encoded)*2)
	scratch.blockCtx.Sink = &scratch.sink

	// Wildcards (K=0): emit straight into pooled sink.flats (zero SliceIterator alloc).
	scratch.sink.ResetField(len(e.segments))
	for _, seg := range e.segments {
		if wc := seg.Wildcards(); len(wc) > 0 {
			scratch.sink.AddEntries(wc)
		}
	}
	if len(scratch.sink.Iters) > 0 {
		fCursors.AppendCursor(scratch.sink.Iters...)
	}

	fieldCount := 0
	for _, ef := range encoded {
		// Resolve field handles on THIS engine (supports shared encoded slice from CompositeEngine).
		runtime := ef.runtime
		if runtime == nil {
			var ok bool
			runtime, ok = e.fields[ef.field]
			if !ok {
				continue
			}
		}
		if len(runtime.indexes) == 0 {
			continue
		}
		containerName := runtime.codec.Option.IndexType

		scratch.sink.ResetField(len(runtime.indexes) * len(ef.queries))
		for _, index := range runtime.indexes {
			for _, q := range ef.queries {
				if err := index.MatchQueryInto(&scratch.blockCtx, containerName, q); err != nil {
					return nil, fmt.Errorf("field %s index query: %w", ef.field, err)
				}
			}
		}

		if len(scratch.sink.Iters) > 0 {
			fCursors.AppendCursor(scratch.sink.Iters...)
			fieldCount++
		}
	}

	fCursors.Sort()

	if obs != nil && fieldCount > 0 {
		obs.OnCursorInit(fieldCount)
	}

	return fCursors, nil
}

// DumpIndexInfo writes diagnostic information about the engine.
func (e *BooleanEngine) DumpIndexInfo(sb *strings.Builder) {
	var wcCount int
	for _, seg := range e.segments {
		wcCount += len(seg.Wildcards())
	}
	sb.WriteString("\n+++++++ Mmap Searcher info +++++++++++\n")
	sb.WriteString(fmt.Sprintf("wildcard info: count:%d\n", wcCount))
	sb.WriteString(fmt.Sprintf("segments count: %d\n", len(e.segments)))
	sb.WriteString("\n++++++++++++++dump index info end ++++++++++++++++\n")
}
