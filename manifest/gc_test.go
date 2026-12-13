package manifest_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/echoface/be_indexer/v2/internal/filelock"
	"github.com/echoface/be_indexer/v2/manifest"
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
	dry, err := manifest.CollectGarbage(root, manifest.GCOptions{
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
	rep, err := manifest.CollectGarbage(root, manifest.GCOptions{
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

func TestCollectGarbage_ProtectsLockedBuildAndFailsClosedOnCorruptManifest(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	if err := os.MkdirAll(filepath.Join(root, "full", "full-000001"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := manifest.Manifest{
		ManifestVersion: 1,
		IndexName:       "gc-test",
		Generation:      1,
		SchemaHash:      "sha256:abc",
		FormatVersion:   manifest.FormatVersionSegmentV6,
		PostingEncoding: "conjid64-entryid64-v6",
		Full: manifest.FullIndexDescriptor{
			Generation:        1,
			SnapshotWatermark: 10,
			Path:              "full/full-000001",
			Segments:          []manifest.SegmentDescriptor{{SegmentID: 0, File: "segment-000000.bei", Size: 16, Checksum: "sha256:s"}},
		},
	}
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatal(err)
	}

	// Create an aged active tmp/building-* holding .build.lock!
	lockedTmp := filepath.Join(root, "tmp", "building-full-000002-active")
	lk, err := filelock.LockBlocking(filepath.Join(lockedTmp, filelock.BuildLockFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	if err := os.Chtimes(lockedTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rep, err := manifest.CollectGarbage(root, manifest.GCOptions{
		KeepManifests: 1,
		MinAge:        time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("CollectGarbage failed: %v", err)
	}
	if len(rep.RemovedTmpDirs) != 0 {
		t.Fatalf("GC removed locked active build dir: %v", rep.RemovedTmpDirs)
	}
	if _, err := os.Stat(lockedTmp); err != nil {
		t.Fatalf("active locked tmp dir disappeared: %v", err)
	}

	// Once unlocked, aged orphaned tmp dir IS removed.
	if err := lk.Unlock(); err != nil {
		t.Fatal(err)
	}
	rep, err = manifest.CollectGarbage(root, manifest.GCOptions{
		KeepManifests: 1,
		MinAge:        time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("CollectGarbage after unlock failed: %v", err)
	}
	if len(rep.RemovedTmpDirs) != 1 || rep.RemovedTmpDirs[0] != lockedTmp {
		t.Fatalf("expected unlocked old tmp dir removed, got %v", rep.RemovedTmpDirs)
	}

	// Corrupt JSON inside manifests/ forces fail-closed error and deletes nothing.
	if err := os.WriteFile(filepath.Join(root, "manifests", "corrupt.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.CollectGarbage(root, manifest.GCOptions{KeepManifests: 1, MinAge: time.Hour, Now: func() time.Time { return now }}); err == nil {
		t.Fatal("expected CollectGarbage to fail closed on corrupt manifest")
	}
}

func TestCollectGarbage_ConcurrentPublishAndGC(t *testing.T) {
	root := t.TempDir()
	mkFull := func(gen uint64) manifest.Manifest {
		fullRel := fmt.Sprintf("full/full-%06d", gen)
		fullDir := filepath.Join(root, fullRel)
		if err := os.MkdirAll(fullDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fullDir, "segment-000000.bei"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return manifest.Manifest{
			ManifestVersion: 1,
			IndexName:       "conc",
			Generation:      gen,
			SchemaHash:      "sha256:abc",
			FormatVersion:   manifest.FormatVersionSegmentV6,
			PostingEncoding: "conjid64-entryid64-v6",
			Full: manifest.FullIndexDescriptor{
				Generation:        gen,
				SnapshotWatermark: gen * 10,
				Path:              fullRel,
				Segments:          []manifest.SegmentDescriptor{{SegmentID: 0, File: "segment-000000.bei", Size: 1, Checksum: "sha256:x"}},
			},
		}
	}
	if err := manifest.PublishManifest(root, manifest.ManifestFileName(1), mkFull(1)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for g := uint64(2); g <= 15; g++ {
			if err := manifest.PublishManifest(root, manifest.ManifestFileName(g), mkFull(g)); err != nil {
				t.Errorf("PublishManifest gen %d: %v", g, err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := manifest.CollectGarbage(root, manifest.GCOptions{KeepManifests: 2, MinAge: time.Nanosecond}); err != nil {
				t.Errorf("CollectGarbage iter %d: %v", i, err)
			}
		}
	}()
	wg.Wait()

	cur, err := os.ReadFile(filepath.Join(root, "CURRENT"))
	if err != nil {
		t.Fatal(err)
	}
	name, _, err := manifest.ResolveManifestRef(root, string(cur))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "manifests", name)); err != nil {
		t.Fatalf("CURRENT manifest %s was deleted under concurrent publish/GC: %v", name, err)
	}
}
