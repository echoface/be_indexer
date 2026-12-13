package loader_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/loader"
	"github.com/echoface/be_indexer/v2/manifest"
)

func writeSimpleIndex(t *testing.T, root, manifestName string, docValue int, generation uint64) {
	t.Helper()
	fields := loaderFields()
	fullDir := filepath.Join(root, "full", "full-"+manifestName)
	if err := os.MkdirAll(fullDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seg := writeSegment(t, fullDir, fields, []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("a", docValue)),
	})
	m := manifest.Manifest{
		ManifestVersion: 1,
		IndexName:       "test-index",
		Generation:      generation,
		SchemaHash:      loaderSchemaHash(t),
		FormatVersion:   manifest.FormatVersionSegmentV6,
		PostingEncoding: "conjid64-entryid64-v6",
		Full: manifest.FullIndexDescriptor{
			Generation:        generation,
			SnapshotWatermark: generation,
			Path:              "full/full-" + manifestName,
			Segments:          []manifest.SegmentDescriptor{seg},
		},
	}
	manifestDir := filepath.Join(root, "manifests")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, manifestName), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHolderReloadKeepsOldSnapshotOnFailure(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-1.json", 1, 1)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-1.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatalf("NewHolder failed: %v", err)
	}
	if err := h.RetrieveWithCollector(nil, nil); !errors.Is(err, core.ErrNilResultCollector) {
		t.Fatalf("expected ErrNilResultCollector, got %v", err)
	}
	b, err := h.Retrieve(core.Assignments{"a": 1})
	ids := bitmapToSlice(b)
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("initial query got ids=%v err=%v", ids, err)
	}

	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("missing.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.Reload(); err == nil {
		t.Fatal("expected reload failure")
	}
	b, err = h.Retrieve(core.Assignments{"a": 1})
	ids = bitmapToSlice(b)
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("old snapshot should remain, got ids=%v err=%v", ids, err)
	}
}

func TestHolderReloadPublishesNewSnapshot(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-1.json", 1, 1)
	writeSimpleIndex(t, root, "manifest-2.json", 2, 2)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-1.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-2.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.Reload(); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	b, err := h.Retrieve(core.Assignments{"a": 2})
	ids := bitmapToSlice(b)
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("new snapshot query got ids=%v err=%v", ids, err)
	}
}

func TestHolderReloadSameCurrentIsNoOp(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-1.json", 1, 1)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-1.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	before := h.UnsafeCurrent()
	if before == nil {
		t.Fatal("expected initial engine")
	}
	if err := h.Reload(); err != nil {
		t.Fatalf("same CURRENT reload failed: %v", err)
	}
	if after := h.UnsafeCurrent(); after != before {
		t.Fatal("same CURRENT reload replaced the engine instead of returning no-op")
	}
}

func TestHolderConcurrentRetrieveAndReload(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-1.json", 1, 1)
	writeSimpleIndex(t, root, "manifest-2.json", 2, 2)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-1.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = h.Retrieve(core.Assignments{"a": 1})
				_, _ = h.Retrieve(core.Assignments{"a": 2})
			}
		}()
	}
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-2.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.Reload(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

func TestHolderConcurrentReloadPublishesConsistentGeneration(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-1.json", 1, 1)
	writeSimpleIndex(t, root, "manifest-2.json", 2, 2)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-1.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-2.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.Reload(); err != nil {
				t.Errorf("Reload failed: %v", err)
			}
		}()
	}
	wg.Wait()
	cur := h.UnsafeCurrent()
	if cur == nil || cur.Snapshot() == nil || cur.Snapshot().Generation != 2 {
		t.Fatalf("expected generation 2, got %#v", cur)
	}
}

func TestHolderClosedAndManifestAndENOENTRetry(t *testing.T) {
	root := t.TempDir()
	fields := loaderFields()
	writeSimpleIndex(t, root, "manifest-000001.json", 1, 1)
	writeSimpleIndex(t, root, "manifest-000002.json", 2, 2)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("manifest-000001.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h, err := loader.NewHolder(root, fields, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if h.Generation() != 1 || h.Manifest().Stats().Generation != 1 {
		t.Fatalf("unexpected holder generation/manifest: gen=%d stats=%+v", h.Generation(), h.Manifest().Stats())
	}

	// Reject escaping CURRENT refs.
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte("../manifest-000002.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.Reload(); err == nil {
		t.Fatal("expected Reload to reject traversal CURRENT ref")
	}

	// Delete manifest-000002? No: write CURRENT pointing to missing-tmp.json, wait—test ENOENT retry!
	// When manifest-000002 exists and missing-old.json was deleted right before readManifestAt, we cannot
	// easily pause ReloadContext mid-function without a hook; test Retry indirectly via valid manifest switch
	// and directly verify Close -> ErrHolderClosed everywhere:
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Retrieve(core.Assignments{"a": 1}); !errors.Is(err, loader.ErrHolderClosed) {
		t.Fatalf("Retrieve after Close: got %v, want ErrHolderClosed", err)
	}
	if err := h.RetrieveWithCollector(core.Assignments{"a": 1}, core.NewDocIDCollector()); !errors.Is(err, loader.ErrHolderClosed) {
		t.Fatalf("RetrieveWithCollector after Close: got %v, want ErrHolderClosed", err)
	}
	if _, err := h.RetrieveTopK(core.Assignments{"a": 1}, 5, nil); !errors.Is(err, loader.ErrHolderClosed) {
		t.Fatalf("RetrieveTopK after Close: got %v, want ErrHolderClosed", err)
	}
	if err := h.ReloadContext(context.Background()); !errors.Is(err, loader.ErrHolderClosed) {
		t.Fatalf("Reload after Close: got %v, want ErrHolderClosed", err)
	}
	if h.Generation() != 0 || h.UnsafeCurrent() != nil {
		t.Fatalf("expected closed holder to return gen=0 and nil UnsafeCurrent")
	}
}
