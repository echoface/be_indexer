package manifest_test

import (
	"testing"

	"github.com/echoface/be_indexer/v2/manifest"
)

func TestManifestStats(t *testing.T) {
	m := manifest.Manifest{
		Generation: 5,
		Full: manifest.FullIndexDescriptor{
			Generation: 2,
			Segments: []manifest.SegmentDescriptor{
				{SegmentID: 0, DocCount: 100, Size: 1024},
				{SegmentID: 1, DocCount: 50, Size: 512},
			},
		},
		Deltas: []manifest.DeltaIndexDescriptor{
			{
				Generation:      3,
				ChangedDocCount: 10,
				DeletedDocCount: 2,
				Segments: []manifest.SegmentDescriptor{
					{SegmentID: 0, DocCount: 8, Size: 128},
				},
			},
			{
				Generation:      5,
				ChangedDocCount: 5,
				DeletedDocCount: 5,
			},
		},
	}

	got := m.Stats()
	want := manifest.ManifestStats{
		Generation:      5,
		FullGeneration:  2,
		FullDocCount:    150,
		FullSegments:    2,
		FullBytes:       1536,
		DeltaCount:      2,
		DeltaSegments:   1,
		DeltaDocCount:   8,
		DeltaBytes:      128,
		ChangedDocCount: 15,
		DeletedDocCount: 7,
	}
	if got != want {
		t.Fatalf("Stats() = %+v, want %+v", got, want)
	}
}
