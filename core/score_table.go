package core

import (
	"sync/atomic"
)

// ScoreSource maps a DocID to its ranking score. Implementations must be
// immutable once published: a retrieval snapshots the source once and relies
// on it returning consistent scores for the whole query.
type ScoreSource interface {
	// Score returns the score for id and whether id has a score at all.
	Score(id DocID) (float64, bool)
}

// ScoredDoc pairs a matched DocID with its ranking score.
type ScoredDoc struct {
	DocID DocID
	Score float64
}

// AtomicScoreSource is a concurrency-safe holder for an immutable
// ScoreSource. Producers build a complete new source and Store it; each
// retrieval Snapshot()s once and uses that snapshot for its entire lifetime.
type AtomicScoreSource struct {
	ptr atomic.Pointer[scoreSourceBox]
}

type scoreSourceBox struct{ src ScoreSource }

func (s *AtomicScoreSource) Store(src ScoreSource) {
	s.ptr.Store(&scoreSourceBox{src: src})
}

// Snapshot returns the currently published source, or nil when none has been
// stored yet.
func (s *AtomicScoreSource) Snapshot() ScoreSource {
	p := s.ptr.Load()
	if p == nil {
		return nil
	}
	return p.src
}
