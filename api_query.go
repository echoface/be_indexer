package be_indexer

import (
	"context"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/engine"
	"github.com/echoface/be_indexer/oracle"
)

type (
	Engine                     = engine.BooleanEngine
	ConjID                     = core.ConjID
	EntryID                    = core.EntryID
	Term                       = core.Term
	PostingIterator            = core.PostingIterator
	DocVisibilityMask          = core.DocVisibilityMask
	BitmapDocSet               = core.BitmapDocSet
	ResultCollector            = core.ResultCollector
	DuplicateTolerantCollector = core.DuplicateTolerantCollector
	CollectResult              = core.CollectResult
	DocIDCollector             = core.DocIDCollector
	RetrieveContext            = core.RetrieveContext
	QueryOption                = core.QueryOption
	RetrieveObserver           = core.RetrieveObserver
	FieldErrorObserver         = core.FieldErrorObserver
	DocumentExplain            = oracle.DocumentExplain
	ConjunctionExplain         = oracle.ConjunctionExplain
	PredicateExplain           = oracle.PredicateExplain
	PredicateStatus            = oracle.PredicateStatus
)

const (
	CollectContinue = core.CollectContinue
	CollectStop     = core.CollectStop
)

var (
	ErrFieldNotConfigured       = core.ErrFieldNotConfigured
	ErrUnknownQueryField        = core.ErrUnknownQueryField
	ErrFieldIndexMissing        = core.ErrFieldIndexMissing
	ErrUnsupportedPredicate     = core.ErrUnsupportedPredicate
	ErrUnknownContainer         = core.ErrUnknownContainer
	ErrNilResultCollector       = core.ErrNilResultCollector
	ErrDuplicateResultCollector = core.ErrDuplicateResultCollector
	ErrQueryStepLimitExceeded   = core.ErrQueryStepLimitExceeded
)

// NewEngine validates the schema and binds immutable segment readers. Close the
// engine only after its queries finish; it owns the readers after successful construction.
func NewEngine(fields Schema, segments []*SegmentReader) (*Engine, error) {
	return engine.NewBooleanEngine(fields, segments)
}

// NewDocVisibilityMask creates a visibility mask to configure before publishing an engine.
func NewDocVisibilityMask() *DocVisibilityMask { return core.NewDocVisibilityMask() }

// NewBitmapDocSet creates a mutable set of document IDs.
func NewBitmapDocSet(ids ...DocID) *BitmapDocSet { return core.NewBitmapDocSet(ids...) }

// NewDocIDCollector creates a reusable bitmap collector. Reset it between queries.
func NewDocIDCollector() *DocIDCollector { return core.NewDocIDCollector() }

// ExplainDocument evaluates doc against assigns using schema's configured encoders
// and explains why each conjunction and predicate matched, missed, or was vetoed.
func ExplainDocument(schema Schema, doc *Document, assigns Assignments) (DocumentExplain, error) {
	return oracle.ExplainDocument(schema, doc, assigns)
}

// WithContext attaches cooperative cancellation/timeout to a retrieval call.
func WithContext(ctx context.Context) QueryOption {
	return func(rc *RetrieveContext) { rc.Ctx = ctx }
}

// WithMaxSteps bounds the number of matchConjunctions loop steps before aborting
// with ErrQueryStepLimitExceeded. Values <= 0 disable the limit.
func WithMaxSteps(maxSteps int) QueryOption {
	return func(rc *RetrieveContext) { rc.MaxSteps = maxSteps }
}

// WithObserver attaches synchronous per-layer retrieval instrumentation.
func WithObserver(observer RetrieveObserver) QueryOption {
	return func(ctx *RetrieveContext) { ctx.Observer = observer }
}

// WithStrictQuery returns encoding/container errors instead of skipping the
// failing lookup. Lenient skipping can suppress includes or bypass exclusions.
func WithStrictQuery() QueryOption { return func(ctx *RetrieveContext) { ctx.StrictQuery = true } }

// WithScorePruning controls certified score skips; disabling them still gives exact Top K.
func WithScorePruning(enabled bool) QueryOption {
	return func(ctx *RetrieveContext) { ctx.DisableScorePruning = !enabled }
}
