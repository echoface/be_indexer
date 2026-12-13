package be_indexer

import "github.com/echoface/be_indexer/v2/core"

type (
	TopKCollector    = core.TopKCollector
	ScoreSource      = core.ScoreSource
	ScoredDoc        = core.ScoredDoc
	ScoreTable       = core.ScoreTable
	MissingScoreMode = core.MissingScoreMode
)

const (
	MissingScoreZero = core.MissingScoreZero
	MissingScoreSkip = core.MissingScoreSkip
)

// NewTopKCollector creates a reusable collector. With scores it returns exact
// best-k matches; with nil scores it stops at any first k unique matches.
func NewTopKCollector(k int, scores ScoreSource) *TopKCollector {
	return core.NewTopKCollector(k, scores)
}

// NewScoreTable builds an immutable score sidecar indexed by strictly ascending
// signed DocIDs with certified block-max bounds and O(1) lookup for dense IDs.
func NewScoreTable(ids []DocID, scores []float64) (*ScoreTable, error) {
	return core.NewScoreTable(ids, scores)
}
