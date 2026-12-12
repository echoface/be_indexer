package be_indexer

import (
	"context"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/engine"
	"github.com/echoface/be_indexer/loader"
	"github.com/echoface/be_indexer/oracle"
	"github.com/echoface/be_indexer/segment"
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
	ExplainOptions             = oracle.ExplainOptions
	ExplainOption              = oracle.ExplainOption
)

const (
	CollectContinue            = core.CollectContinue
	CollectStop                = core.CollectStop
	PredicateMatched           = oracle.PredicateMatched
	PredicateMissingField      = oracle.PredicateMissingField
	PredicateMismatch          = oracle.PredicateMismatch
	PredicateVetoed            = oracle.PredicateVetoed
	PredicateNotVetoed         = oracle.PredicateNotVetoed
	PredicateEncodeError       = oracle.PredicateEncodeError
	PredicateUnindexedField    = oracle.PredicateUnindexedField
	PredicateIgnoredUnindexed  = oracle.PredicateIgnoredUnindexed
	PredicateInvalidConstraint = oracle.PredicateInvalidConstraint
)

var (
	ErrFieldNotConfigured       = core.ErrFieldNotConfigured
	ErrUnknownQueryField        = core.ErrUnknownQueryField
	ErrFieldIndexMissing        = core.ErrFieldIndexMissing
	ErrUnsupportedPredicate     = core.ErrUnsupportedPredicate
	ErrUnknownContainer         = core.ErrUnknownContainer
	ErrExplainUnsupported       = segment.ErrExplainUnsupported
	ErrNilResultCollector       = core.ErrNilResultCollector
	ErrDuplicateResultCollector = core.ErrDuplicateResultCollector
	ErrQueryStepLimitExceeded   = core.ErrQueryStepLimitExceeded
	ErrEngineClosed             = engine.ErrEngineClosed
	ErrHolderClosed             = loader.ErrHolderClosed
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
// and registered container matchers, explaining why each conjunction and predicate
// matched, missed, was vetoed, or would be rejected at build time.
func ExplainDocument(schema Schema, doc *Document, assigns Assignments, opts ...ExplainOption) (DocumentExplain, error) {
	return oracle.ExplainDocument(schema, doc, assigns, opts...)
}

// WithExplainIgnoreUnindexedFields mirrors BuildOptions.IgnoreUnindexedFields in ExplainDocument.
func WithExplainIgnoreUnindexedFields(ignore bool) ExplainOption {
	return oracle.WithExplainIgnoreUnindexedFields(ignore)
}

// WithExplainSkipInvalidFields mirrors WithSkipInvalidFields() in ExplainDocument.
func WithExplainSkipInvalidFields(skip bool) ExplainOption {
	return oracle.WithExplainSkipInvalidFields(skip)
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

// WithSkipInvalidFields treats known schema fields whose assignment fails
// EncodeAssignment as absent instead of returning an error, reporting each
// skipped field via FieldErrorObserver if attached.
//
// WARNING: skipping a field also bypasses Exclude constraints on that field.
// Container MatchQuery errors always abort retrieval regardless of this option.
func WithSkipInvalidFields() QueryOption {
	return func(ctx *RetrieveContext) { ctx.SkipInvalidFields = true }
}

// WithScorePruning controls certified score skips; disabling them still gives exact Top K.
func WithScorePruning(enabled bool) QueryOption {
	return func(ctx *RetrieveContext) { ctx.DisableScorePruning = !enabled }
}
