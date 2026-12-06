package manifest_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/echoface/be_indexer/manifest"
)

func TestGCGenerations(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	freshTime := now.Add(-10 * time.Minute)

	mkDirWithTime := func(rel string, mt time.Time) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}

	writeManifest := func(name string, gen uint64, fullRel, deltaRel string, mt time.Time) {
		m := manifest.Manifest{
			ManifestVersion: 1,
			IndexName:       "gc-test",
			Generation:      gen,
			SchemaHash:      "sha256:abc",
			FormatVersion:   manifest.FormatVersionSegmentV6,
			PostingEncoding: "conjid64-entryid64-v6",
			Full: manifest.FullIndexDescriptor{
				Generation:        gen,
				SnapshotWatermark: gen * 10,
				Path:              fullRel,
				Segments: []manifest.SegmentDescriptor{{
					SegmentID: 0, File: "segment-000000.bei", Size: 16, Checksum: "sha256:s",
				}},
			},
		}
		if deltaRel != "" {
			m.Deltas = []manifest.DeltaIndexDescriptor{{
				Generation:             gen,
				FromWatermarkExclusive: gen * 10,
				ToWatermarkInclusive:   gen*10 + 5,
				Path:                   deltaRel,
				Segments: []manifest.SegmentDescriptor{{
					SegmentID: 0, File: "segment-000000.bei", Size: 16, Checksum: "sha256:d",
				}},
			}}
		}
		if err := manifest.PublishManifest(root, name, m); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(root, "manifests", name)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// Gen 1 (old, unreferenced after keeping 2)
	full1 := mkDirWithTime("full/full-000001", oldTime)
	delta1 := mkDirWithTime("delta/delta-000001", oldTime)
	writeManifest("manifest-000001.json", 1, "full/full-000001", "delta/delta-000001", oldTime)

	// Gen 2 (kept via KeepManifests=2)
	full2 := mkDirWithTime("full/full-000002", oldTime)
	writeManifest("manifest-000002.json", 2, "full/full-000002", "", oldTime)

	// Gen 3 (CURRENT)
	full3 := mkDirWithTime("full/full-000003", oldTime)
	writeManifest("manifest-000003.json", 3, "full/full-000003", "", oldTime)

	// Aged orphan tmp dir vs fresh in-progress tmp dir
	oldTmp := mkDirWithTime("tmp/building-full-000099-old", oldTime)
	freshTmp := mkDirWithTime("tmp/building-full-000100-new", freshTime)

	// DryRun first
	dry, err := manifest.GCGenerations(root, manifest.GCOptions{
		KeepManifests: 2,
		MinAge:        time.Hour,
		DryRun:        true,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.RemovedManifests) != 1 || len(dry.RemovedFullDirs) != 1 || len(dry.RemovedDeltaDirs) != 1 || len(dry.RemovedTmpDirs) != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dry)
	}
	if _, err := os.Stat(full1); err != nil {
		t.Fatalf("dry-run must not delete %s", full1)
	}

	// Real GC
	rep, err := manifest.GCGenerations(root, manifest.GCOptions{
		KeepManifests: 2,
		MinAge:        time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.RemovedManifests) != 1 || len(rep.RemovedFullDirs) != 1 || len(rep.RemovedDeltaDirs) != 1 || len(rep.RemovedTmpDirs) != 1 {
		t.Fatalf("unexpected gc report: %+v", rep)
	}

	// Removed paths gone
	for _, gone := range []string{full1, delta1, oldTmp, filepath.Join(root, "manifests", "manifest-000001.json")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, stat err=%v", gone, err)
		}
	}
	// Kept paths intact
	for _, kept := range []string{full2, full3, freshTmp, filepath.Join(root, "manifests", "manifest-000002.json"), filepath.Join(root, "manifests", "manifest-000003.json")} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s kept, stat err=%v", kept, err)
		}
	}
}
