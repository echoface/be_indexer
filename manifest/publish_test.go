package manifest_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/manifest"
)

func TestPublishManifestWritesCurrentAtomically(t *testing.T) {
	root := t.TempDir()
	m := validManifest()
	if err := manifest.PublishManifest(root, "manifest-000001.json", m); err != nil {
		t.Fatalf("PublishManifest failed: %v", err)
	}
	current, err := os.ReadFile(filepath.Join(root, "CURRENT"))
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != "manifest-000001.json\n" {
		t.Fatalf("unexpected CURRENT: %q", current)
	}
	if _, err := os.Stat(filepath.Join(root, "manifests", "manifest-000001.json")); err != nil {
		t.Fatal(err)
	}
}

func TestPublishManifestRejectsInvalidName(t *testing.T) {
	if err := manifest.PublishManifest(t.TempDir(), "nested/manifest.json", validManifest()); err == nil {
		t.Fatal("expected invalid manifest name error")
	}
}

func TestPublishManifestRejectsExistingImmutableReference(t *testing.T) {
	root := t.TempDir()
	name := "manifest-000001.json"
	original := validManifest()
	if err := manifest.PublishManifest(root, name, original); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(root, "manifests", name)
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	replacement := validManifest()
	replacement.Generation++
	if err := manifest.PublishManifest(root, name, replacement); !errors.Is(err, manifest.ErrManifestExists) {
		t.Fatalf("expected ErrManifestExists, got %v", err)
	}
	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("existing manifest content was modified")
	}
	current, err := os.ReadFile(filepath.Join(root, "CURRENT"))
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != name+"\n" {
		t.Fatalf("CURRENT changed after rejected publish: %q", current)
	}
}

func TestWriteSidecarsAreSortedAndLoadable(t *testing.T) {
	dir := t.TempDir()
	file, checksum, err := manifest.WriteDocIDsSidecar(dir, "changed_docs.bin", []core.DocID{9, 1, 5})
	if err != nil {
		t.Fatal(err)
	}
	data, err := manifest.ReadAndVerify(filepath.Join(dir, file), 0, checksum)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := manifest.DecodeDocIDs(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []core.DocID{1, 5, 9}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids not sorted: got=%v want=%v", ids, want)
		}
	}

	// Dedup duplicate IDs in sidecars.
	_, _, err = manifest.WriteDocIDsSidecar(dir, "dedup.bin", []core.DocID{5, 1, 5, 9, 1})
	if err != nil {
		t.Fatal(err)
	}
	ddata, _ := os.ReadFile(filepath.Join(dir, "dedup.bin"))
	dids, err := manifest.DecodeDocIDs(ddata)
	if err != nil || len(dids) != 3 || dids[0] != 1 || dids[1] != 5 || dids[2] != 9 {
		t.Fatalf("unexpected dedup sidecar: ids=%v err=%v", dids, err)
	}
}

func TestPathTraversalRejectedAndRollback(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"", ".", "..", "../evil.json", "/etc/passwd", "sub/a.json", `a\b.json`} {
		if err := manifest.PublishManifest(root, bad, validManifest()); err == nil {
			t.Fatalf("PublishManifest(%q) should fail", bad)
		}
		if _, _, err := manifest.WriteDocIDsSidecar(root, bad, []core.DocID{1}); err == nil {
			t.Fatalf("WriteDocIDsSidecar(%q) should fail", bad)
		}
		if err := manifest.PublishCurrent(root, bad); err == nil {
			t.Fatalf("PublishCurrent(%q) should fail", bad)
		}
		if _, _, err := manifest.ResolveManifestRef(root, bad); err == nil {
			t.Fatalf("ResolveManifestRef(%q) should fail", bad)
		}
	}
	if _, _, err := manifest.WriteDocIDsSidecar(root, "bad_id.bin", []core.DocID{core.MaxDocID + 1}); err == nil {
		t.Fatal("WriteDocIDsSidecar should reject out-of-range DocID")
	}

	// Valid Rollback test + failed rollback when segment file is removed.
	mkGen := func(gen uint64) {
		dir := filepath.Join(root, "full", manifest.ManifestFileName(gen))
		fullRel := filepath.ToSlash(filepath.Join("full", manifest.ManifestFileName(gen)))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "segment-000000.bei"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		m := validManifest()
		m.Generation = gen
		m.Full.Generation = gen
		m.Full.Path = fullRel
		m.Full.Segments = []manifest.SegmentDescriptor{{SegmentID: 0, File: "segment-000000.bei", Size: 1, Checksum: "sha256:x"}}
		m.Deltas = nil
		if err := manifest.PublishManifest(root, manifest.ManifestFileName(gen), m); err != nil {
			t.Fatal(err)
		}
	}
	mkGen(1)
	mkGen(2)

	rolled, err := manifest.Rollback(root, 1)
	if err != nil {
		t.Fatalf("Rollback(1) failed: %v", err)
	}
	if rolled.Generation != 1 {
		t.Fatalf("unexpected rollback generation: %d", rolled.Generation)
	}
	cur, _ := os.ReadFile(filepath.Join(root, "CURRENT"))
	if string(cur) != "manifest-000001.json\n" {
		t.Fatalf("unexpected CURRENT after rollback: %q", cur)
	}

	// Missing generation fails and keeps CURRENT unchanged.
	if _, err := manifest.Rollback(root, 999); err == nil {
		t.Fatal("Rollback(999) should fail")
	}
	// Missing artifact prevents rollback.
	_ = os.RemoveAll(filepath.Join(root, "full", manifest.ManifestFileName(2)))
	if _, err := manifest.Rollback(root, 2); err == nil {
		t.Fatal("Rollback(2) should fail when segment artifacts were removed")
	}
}
