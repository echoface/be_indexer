package engine

import (
	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/internal/scoreprune"
)

// IndexSnapshot is an immutable serving view composed from a long-window full
// index and an optional short-window delta index.
//
// Query semantics:
//
//	Result = (FullResult - ChangedDocs) ∪ (DeltaResult - DeletedDocs)
type IndexSnapshot struct {
	Generation uint64

	FullEngine *BooleanEngine
	// DeltaEngines contains per-delta engines with older delta versions filtered
	// by later changed_docs.
	DeltaEngines []*BooleanEngine

	ChangedDocs *core.BitmapDocSet
	DeletedDocs *core.BitmapDocSet
}

// CompositeEngine executes queries against an immutable full+delta snapshot.
type CompositeEngine struct {
	snapshot *IndexSnapshot
	scores   *core.AtomicScoreSource
}

// NewCompositeEngine creates a full+delta query engine from snapshot.
func NewCompositeEngine(snapshot *IndexSnapshot) *CompositeEngine {
	return &CompositeEngine{snapshot: snapshot, scores: &core.AtomicScoreSource{}}
}

// NewCompositeEngineWithScoreSource creates a full+delta query engine sharing a
// caller-owned AtomicScoreSource (used by loader.Holder so score refreshes are
// visible both through Holder and UnsafeCurrent).
func NewCompositeEngineWithScoreSource(snapshot *IndexSnapshot, scores *core.AtomicScoreSource) *CompositeEngine {
	if scores == nil {
		scores = &core.AtomicScoreSource{}
	}
	return &CompositeEngine{snapshot: snapshot, scores: scores}
}

// Snapshot returns the immutable snapshot used by this engine.
func (e *CompositeEngine) Snapshot() *IndexSnapshot {
	if e == nil {
		return nil
	}
	return e.snapshot
}

// primaryFields returns the field map of the first non-nil engine so
// CompositeEngine can encode Assignments once and reuse the encoded queries
// across Full and all Delta layers.
func (s *IndexSnapshot) primaryFields() map[core.FieldName]*runtimeField {
	if s.FullEngine != nil {
		return s.FullEngine.fields
	}
	for _, de := range s.DeltaEngines {
		if de != nil {
			return de.fields
		}
	}
	return nil
}

// Retrieve returns matched DocIDs as a BitmapDocSet for assignments.
// Assignments are encoded once and shared across Full and all Delta engines.
func (e *CompositeEngine) Retrieve(queries core.Assignments, opts ...core.QueryOption) (*core.BitmapDocSet, error) {
	if e == nil || e.snapshot == nil {
		return core.NewBitmapDocSet(), nil
	}
	s := e.snapshot
	primaryFields := s.primaryFields()
	if primaryFields == nil {
		return core.NewBitmapDocSet(), nil
	}

	ctx := core.NewRetrieveCtx(queries, opts...)
	if ctx.Collector != nil {
		return nil, core.ErrDuplicateResultCollector
	}
	if ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return nil, err
		}
	}

	scratch := pickScratch()
	defer scratch.release()

	encoded, err := encodeAssignmentsWithFields(&ctx, primaryFields, queries, scratch)
	if err != nil {
		return nil, err
	}
	// Clear runtime pointers so each layer resolves its own segment handles.
	for i := range encoded {
		encoded[i].runtime = nil
	}

	var fullSet *core.BitmapDocSet
	if s.FullEngine != nil {
		c := core.PickCollector()
		ctx.Collector = c
		err := s.FullEngine.retrieveEncoded(&ctx, encoded, scratch)
		if err != nil {
			core.PutCollector(c)
			return nil, err
		}
		fullSet = c.Bitmap().Clone()
		core.PutCollector(c)
	} else {
		fullSet = core.NewBitmapDocSet()
	}

	var deltaSet *core.BitmapDocSet
	for _, deltaEngine := range s.DeltaEngines {
		if deltaEngine == nil {
			continue
		}
		c := core.PickCollector()
		ctx.Collector = c
		err := deltaEngine.retrieveEncoded(&ctx, encoded, scratch)
		if err != nil {
			core.PutCollector(c)
			return nil, err
		}
		res := c.Bitmap().Clone()
		core.PutCollector(c)
		if deltaSet == nil {
			deltaSet = res
		} else {
			deltaSet.Or(res)
		}
	}

	if s.ChangedDocs.Cardinality() > 0 {
		fullSet.AndNot(s.ChangedDocs)
	}
	if s.DeletedDocs.Cardinality() > 0 {
		deltaSet.AndNot(s.DeletedDocs)
	}

	fullSet.Or(deltaSet)
	return fullSet, nil
}

// RetrieveWithCollector streams visible full+delta matches through one shared
// collector, encoding Assignments once across all layers.
//
// When collector implements scoreprune.Competitive (e.g. scored TopKCollector),
// Delta layers run BEFORE Full: because (Full \ ChangedDocs) and
// (Delta \ DeletedDocs) are strictly disjoint, running the small, fresh Delta
// layer first populates the Top-K heap cheaply and raises the pruning threshold
// before scanning the large Full index.
func (e *CompositeEngine) RetrieveWithCollector(
	queries core.Assignments, collector core.ResultCollector, opts ...core.QueryOption,
) error {
	if collector == nil {
		return core.ErrNilResultCollector
	}
	if e == nil || e.snapshot == nil {
		return nil
	}
	s := e.snapshot
	primaryFields := s.primaryFields()
	if primaryFields == nil {
		return nil
	}

	ctx := core.NewRetrieveCtx(queries, opts...)
	if ctx.Collector != nil {
		return core.ErrDuplicateResultCollector
	}
	if ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return err
		}
	}

	filtered := &filteredCollector{next: prepareCollector(collector)}
	var sink core.ResultCollector = filtered
	isCompetitive := false
	if next, ok := filtered.next.(scoreprune.Competitive); ok {
		sink = &competitiveFilteredCollector{filteredCollector: filtered, competitive: next}
		isCompetitive = true
	}
	ctx.Collector = sink

	scratch := pickScratch()
	defer scratch.release()

	encoded, err := encodeAssignmentsWithFields(&ctx, primaryFields, queries, scratch)
	if err != nil {
		return err
	}
	for i := range encoded {
		encoded[i].runtime = nil
	}

	runFull := func() error {
		if s.FullEngine == nil || filtered.stopped {
			return nil
		}
		filtered.deny = s.ChangedDocs
		return s.FullEngine.retrieveEncoded(&ctx, encoded, scratch)
	}
	runDeltas := func() error {
		filtered.deny = s.DeletedDocs
		for _, delta := range s.DeltaEngines {
			if filtered.stopped {
				break
			}
			if delta == nil {
				continue
			}
			if err := delta.retrieveEncoded(&ctx, encoded, scratch); err != nil {
				return err
			}
		}
		return nil
	}

	if isCompetitive && !ctx.DisableScorePruning {
		if err := runDeltas(); err != nil {
			return err
		}
		return runFull()
	}
	if err := runFull(); err != nil {
		return err
	}
	return runDeltas()
}

type filteredCollector struct {
	next    core.ResultCollector
	deny    *core.BitmapDocSet
	stopped bool
}

func (*filteredCollector) AcceptsDuplicates() bool { return true }

func (c *filteredCollector) Add(id core.DocID) core.CollectResult {
	if c.stopped {
		return core.CollectStop
	}
	if c.deny != nil && c.deny.Contains(id) {
		return core.CollectContinue
	}
	result := c.next.Add(id)
	c.stopped = result == core.CollectStop
	return result
}

type competitiveFilteredCollector struct {
	*filteredCollector
	competitive scoreprune.Competitive
}

func (c *competitiveFilteredCollector) NextCompetitiveCandidate(s scoreprune.Seal, entry uint64) uint64 {
	return c.competitive.NextCompetitiveCandidate(s, entry)
}

func (s *IndexSnapshot) Close() error {
	if s == nil {
		return nil
	}
	var firstErr error
	record := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.FullEngine != nil {
		record(s.FullEngine.Close())
	}
	for _, de := range s.DeltaEngines {
		record(de.Close())
	}
	return firstErr
}

func (e *CompositeEngine) Close() error {
	if e == nil {
		return nil
	}
	return e.snapshot.Close()
}
