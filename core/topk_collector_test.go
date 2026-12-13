package core

import (
	"math/rand"
	"sort"
	"testing"
)

func TestTopKCollector_NoScoreStopsAtK(t *testing.T) {
	c := NewTopKCollector(3, nil)
	for _, id := range []DocID{7, 7, 9, 12} {
		if c.Add(id) == CollectStop {
			break
		}
	}
	got := c.DocIDs()
	if len(got) != 3 {
		t.Fatalf("want 3 docs, got %v", got)
	}
	if got[0] != 7 || got[1] != 9 || got[2] != 12 {
		t.Fatalf("want first 3 unique ids, got %v", got)
	}
}

func TestTopKCollector_ScoredKeepsHighest(t *testing.T) {
	scores := map[DocID]float64{1: 0.1, 2: 0.9, 3: 0.5, 4: 0.7}
	src := NewMapScoreSourceForTest(scores)
	c := NewTopKCollector(2, src)
	for _, id := range []DocID{1, 2, 3, 4, 1} {
		_ = c.Add(id)
	}
	got := c.Scored()
	if len(got) != 2 || got[0].DocID != 2 || got[1].DocID != 4 {
		t.Fatalf("want [2 4], got %v", got)
	}
}

func TestTopKCollector_MissingScoreModes(t *testing.T) {
	scores := NewMapScoreSourceForTest(map[DocID]float64{1: 0.2, 3: 0.5})

	zero := NewTopKCollector(2, scores)
	for _, id := range []DocID{1, 2, 3} {
		_ = zero.Add(id)
	}
	if got := zero.DocIDs(); len(got) != 2 || got[0] != 3 || got[1] != 1 {
		t.Fatalf("MissingScoreZero: want [3 1], got %v", got)
	}

	skip := NewTopKCollector(2, scores)
	skip.SetMissingScoreMode(MissingScoreSkip)
	for _, id := range []DocID{1, 2, 2, 3} {
		_ = skip.Add(id)
	}
	if got := skip.DocIDs(); len(got) != 2 || got[0] != 3 || got[1] != 1 {
		t.Fatalf("MissingScoreSkip: want [3 1], got %v", got)
	}
}

func TestScoreTableLookup(t *testing.T) {
	ids := []DocID{5, 42, 100}
	scores := []float64{0.5, 2.5, 1.5}
	tbl, err := NewScoreTable(ids, scores)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		got, ok := tbl.Score(id)
		if !ok || got != scores[i] {
			t.Fatalf("id %d: got (%v,%v) want (%v,true)", id, got, ok, scores[i])
		}
	}
	if _, ok := tbl.Score(6); ok {
		t.Fatal("absent id should miss")
	}

	dense, err := NewScoreTable([]DocID{1000, 1001, 1002}, []float64{1, NaNForTest(), 3})
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := dense.Score(1000); !ok || s != 1 {
		t.Fatal("base entry wrong")
	}
	if _, ok := dense.Score(1001); ok {
		t.Fatal("NaN slot should be absent")
	}
	if s, ok := dense.Score(1002); !ok || s != 3 {
		t.Fatal("last entry wrong")
	}
	if _, ok := dense.Score(999); ok {
		t.Fatal("below base should miss")
	}
	if _, ok := dense.Score(1003); ok {
		t.Fatal("past end should miss")
	}
}

func TestTopKCollector_FuzzOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for iter := 0; iter < 500; iter++ {
		n := rng.Intn(40)
		k := rng.Intn(8)
		scoreMap := map[DocID]float64{}
		for i := 0; i < n; i++ {
			scoreMap[DocID(i+1)] = float64(rng.Intn(10)) / 10
		}
		src := NewMapScoreSourceForTest(scoreMap)

		want := make([]ScoredDoc, 0, n)
		for id, s := range scoreMap {
			want = append(want, ScoredDoc{DocID: id, Score: s})
		}
		sort.Slice(want, func(i, j int) bool {
			if want[i].Score != want[j].Score {
				return want[i].Score > want[j].Score
			}
			return want[i].DocID < want[j].DocID
		})
		if len(want) > k {
			want = want[:k]
		}

		c := NewTopKCollector(k, src)
		for _, i := range rng.Perm(n) {
			if c.Add(DocID(i+1)) == CollectStop && k > 0 {
				t.Fatalf("scored collector stopped before exhausting its input")
			}
		}
		// Feed all documents again to cover duplicate winners and evicted IDs.
		for _, i := range rng.Perm(n) {
			c.Add(DocID(i + 1))
		}
		got := c.Scored()
		if len(got) != len(want) {
			t.Fatalf("iter %d: got %v want %v", iter, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("iter %d: got %v want %v", iter, got, want)
			}
		}
	}
}
