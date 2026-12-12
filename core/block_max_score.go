package core

import (
	"fmt"
	"math"
	"sort"
)

// competitiveScoreSource augments an immutable score snapshot with certified
// EntryID skips. The same snapshot MUST supply both Score and the bound.
type competitiveScoreSource interface {
	ScoreSource
	// No document in [entry, returned target) may outrank threshold under missing.
	// A conservative implementation may return entry; EndEntryID means none remain.
	nextCompetitive(entry EntryID, threshold ScoredDoc, missing MissingScoreMode) EntryID
}

const scoreBlockSize = 64

// ScoreTable is an index-independent score sidecar. Scores are ordered
// by Segment v6 EntryID's order-preserving biased DocID key, with a tree of best
// (score, signed ID) bounds over 64-document blocks. Dense ranges automatically use
// O(1) offset lookup while sparse IDs use binary search; it works with any
// PostingIterator/container and never changes the segment format.
// Storage is ~16 bytes/scored document plus <1 byte/document for tree bounds.
type ScoreTable struct {
	keys      []uint64
	scores    []float64
	best      []ScoredDoc
	leafBase  int
	denseKeys bool
}

// NewScoreTable builds an immutable score table from strictly ascending signed
// DocIDs. NaN is absent; positive/negative infinity are valid scores. The producer
// may supply a subset or superset of indexed documents. MissingScoreZero
// conservatively disables interval pruning at thresholds <= 0, where unlisted IDs
// might still win.
func NewScoreTable(ids []DocID, scores []float64) (*ScoreTable, error) {
	if len(ids) != len(scores) {
		return nil, fmt.Errorf("score table: ids and scores length mismatch")
	}
	present := 0
	for i, id := range ids {
		if !math.IsNaN(scores[i]) {
			present++
		}
		if !ValidDocID(id) {
			return nil, fmt.Errorf("score table: invalid DocID %d", id)
		}
		if i > 0 && id <= ids[i-1] {
			return nil, fmt.Errorf("score table: ids must be strictly ascending")
		}
	}
	t := &ScoreTable{keys: make([]uint64, 0, present), scores: make([]float64, 0, present)}
	// Segment v6 EntryID uses BiasedDocID = uint64(id + MaxDocID), which is
	// strictly monotonic with ascending signed DocID — no split/reverse needed.
	for i, id := range ids {
		if !math.IsNaN(scores[i]) {
			t.keys = append(t.keys, BiasedDocID(id))
			t.scores = append(t.scores, scores[i])
		}
	}
	if len(t.keys) > 0 {
		t.denseKeys = t.keys[len(t.keys)-1]-t.keys[0] == uint64(len(t.keys)-1)
	}
	blocks := (len(t.keys) + scoreBlockSize - 1) / scoreBlockSize
	t.leafBase = 1
	for t.leafBase < blocks {
		t.leafBase *= 2
	}
	t.best = make([]ScoredDoc, t.leafBase*2)
	for i := range t.best {
		t.best[i] = ScoredDoc{DocID: MaxDocID, Score: math.Inf(-1)}
	}
	for i, key := range t.keys {
		leaf := t.leafBase + i/scoreBlockSize
		d := ScoredDoc{DocID: UnbiasDocID(key), Score: t.scores[i]}
		if less(t.best[leaf], d) {
			t.best[leaf] = d
		}
	}
	for i := t.leafBase - 1; i > 0; i-- {
		t.best[i] = t.best[i*2]
		if less(t.best[i], t.best[i*2+1]) {
			t.best[i] = t.best[i*2+1]
		}
	}
	return t, nil
}

func (t *ScoreTable) Len() int { return len(t.keys) }
func (t *ScoreTable) Score(id DocID) (float64, bool) {
	if !ValidDocID(id) {
		return 0, false
	}
	key := BiasedDocID(id)
	i := t.lowerBound(key)
	if i == len(t.keys) || t.keys[i] != key {
		return 0, false
	}
	return t.scores[i], true
}

// Dense snapshots use direct offsets; sparse IDs retain binary search without
// adding a second document map to the sidecar.
func (t *ScoreTable) lowerBound(key uint64) int {
	if t.denseKeys {
		if key <= t.keys[0] {
			return 0
		}
		offset := key - t.keys[0]
		if offset >= uint64(len(t.keys)) {
			return len(t.keys)
		}
		return int(offset)
	}
	return sort.Search(len(t.keys), func(i int) bool { return t.keys[i] >= key })
}

func (t *ScoreTable) nextCompetitive(entry EntryID, threshold ScoredDoc, missing MissingScoreMode) EntryID {
	if entry.IsEnd() {
		return entry
	}
	// Without a complete index DocID universe, absent IDs cannot be enumerated.
	// Keeping the whole interval is safe, including zero-score tie winners.
	if missing != MissingScoreSkip && threshold.Score <= 0 {
		return entry
	}
	if len(t.keys) == 0 || !less(threshold, t.best[1]) {
		return EndEntryID
	}
	// Segment v6 EntryID = [K:8 | biasedDocID:44 | conjIndex:8 | flags:4].
	// DocID order runs once per K-group (not per (K, index)), so a suffix miss
	// skips straight to the next K-group instead of restarting for every conjIndex.
	key := (uint64(entry) >> 12) & biasedDocIDMask
	start := t.lowerBound(key)
	index := t.nextIndex(start, threshold)
	const kStep uint64 = 1 << 56
	kPrefix := uint64(entry) &^ (kStep - 1)
	if index < 0 {
		if kPrefix == ^(kStep - 1) {
			return EndEntryID
		}
		kPrefix += kStep
		index = t.nextIndex(0, threshold) // root bound above guarantees a winner exists
	}
	target := EntryID(kPrefix | t.keys[index]<<12)
	if target < entry {
		return entry
	} // retain current conjunction index and include/exclude flag
	return target
}

func (t *ScoreTable) nextIndex(start int, threshold ScoredDoc) int {
	if start >= len(t.keys) {
		return -1
	}
	block := start / scoreBlockSize
	// Inspect only the suffix of the current block, then search the max tree.
	if less(threshold, t.best[t.leafBase+block]) {
		if i := t.scanBlock(start, threshold); i >= 0 {
			return i
		}
	}
	block = t.nextBlock(1, 0, t.leafBase, block+1, threshold)
	if block < 0 {
		return -1
	}
	return t.scanBlock(block*scoreBlockSize, threshold)
}
func (t *ScoreTable) scanBlock(start int, threshold ScoredDoc) int {
	end := min((start/scoreBlockSize+1)*scoreBlockSize, len(t.keys))
	for i := start; i < end; i++ {
		if less(threshold, ScoredDoc{DocID: UnbiasDocID(t.keys[i]), Score: t.scores[i]}) {
			return i
		}
	}
	return -1
}

// Search left-to-right with subtree rejection; no query-time scratch allocation.
func (t *ScoreTable) nextBlock(node, lo, hi, start int, threshold ScoredDoc) int {
	if hi <= start || !less(threshold, t.best[node]) {
		return -1
	}
	if hi-lo == 1 {
		return lo
	}
	mid := (lo + hi) / 2
	if b := t.nextBlock(node*2, lo, mid, start, threshold); b >= 0 {
		return b
	}
	return t.nextBlock(node*2+1, mid, hi, start, threshold)
}
