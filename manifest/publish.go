package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/internal/filelock"
)

// ErrManifestExists is returned when publishing would overwrite an immutable
// manifest reference. Callers must choose a new manifest name for new content.
var ErrManifestExists = errors.New("manifest already exists")

// LockPublish acquires the root-level publication/GC advisory lock.
func LockPublish(root string) (*filelock.Lock, error) {
	if root == "" {
		return nil, fmt.Errorf("index root is required")
	}
	return filelock.LockBlocking(filepath.Join(root, filelock.PublishLockFileName))
}

// SyncDirBestEffort flushes directory metadata updates where supported by the OS.
func SyncDirBestEffort(dir string) error {
	return syncDirBestEffort(dir)
}

// AtomicWriteFile writes data to path via a temporary file in the same
// directory and then atomically renames it into place.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDirBestEffort(dir)
}

// WriteManifestAtomically validates and creates an immutable manifest JSON file.
// It writes and fsyncs a temporary file, then atomically links it into place so
// an existing manifest can never be replaced, even by concurrent publishers.
func WriteManifestAtomically(path string, m Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicCreateFile(path, data, 0o644)
}

func atomicCreateFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-manifest-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmpName, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s", ErrManifestExists, path)
		}
		return err
	}
	return syncDirBestEffort(dir)
}

func publishCurrentLocked(root, manifestRef string) error {
	name, _, err := ResolveManifestRef(root, manifestRef)
	if err != nil {
		return err
	}
	return AtomicWriteFile(filepath.Join(root, "CURRENT"), []byte(name+"\n"), 0o644)
}

// PublishCurrent atomically switches CURRENT to a validated manifestRef under PUBLISH.lock.
func PublishCurrent(root, manifestRef string) error {
	lk, err := LockPublish(root)
	if err != nil {
		return err
	}
	defer lk.Unlock()
	return publishCurrentLocked(root, manifestRef)
}

func publishManifest(root, manifestName string, m Manifest, verifyArtifacts bool) error {
	if err := validateSafeFileName("manifest name", manifestName); err != nil {
		return err
	}
	lk, err := LockPublish(root)
	if err != nil {
		return err
	}
	defer lk.Unlock()

	if err := m.Validate(); err != nil {
		return err
	}
	if verifyArtifacts {
		if err := VerifyArtifactsExist(root, m); err != nil {
			return fmt.Errorf("publish generation %d artifacts invalid: %w", m.Generation, err)
		}
	}
	manifestPath := filepath.Join(root, "manifests", manifestName)
	if err := WriteManifestAtomically(manifestPath, m); err != nil {
		return err
	}
	return publishCurrentLocked(root, manifestName)
}

// PublishManifest creates immutable manifests/<manifestName> and atomically
// updates CURRENT under PUBLISH.lock. Reusing a manifest name is rejected.
func PublishManifest(root, manifestName string, m Manifest) error {
	return publishManifest(root, manifestName, m, false)
}

// PublishVerifiedManifest validates m, verifies all referenced full/delta
// artifacts exist under PUBLISH.lock (preventing a concurrent CollectGarbage
// race), creates immutable manifests/<manifestName>, and switches CURRENT.
func PublishVerifiedManifest(root, manifestName string, m Manifest) error {
	return publishManifest(root, manifestName, m, true)
}

// Rollback atomically switches CURRENT back to a previously published, still
// complete generation manifest under PUBLISH.lock.
func Rollback(root string, generation uint64) (Manifest, error) {
	if root == "" {
		return Manifest{}, fmt.Errorf("index root is required")
	}
	if generation == 0 {
		return Manifest{}, fmt.Errorf("generation is required")
	}
	lk, err := LockPublish(root)
	if err != nil {
		return Manifest{}, err
	}
	defer lk.Unlock()

	name := ManifestFileName(generation)
	manifestPath := filepath.Join(root, "manifests", name)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest %s: %w", name, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest %s: %w", name, err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("validate manifest %s: %w", name, err)
	}
	if m.Generation != generation {
		return Manifest{}, fmt.Errorf("manifest %s generation mismatch: got %d, want %d", name, m.Generation, generation)
	}
	if err := VerifyArtifactsExist(root, m); err != nil {
		return Manifest{}, fmt.Errorf("rollback manifest %s artifacts invalid: %w", name, err)
	}
	if err := publishCurrentLocked(root, name); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// WriteDocIDsSidecar validates, sorts, deduplicates, and atomically writes a DocID sidecar.
func WriteDocIDsSidecar(dir, name string, ids []core.DocID) (string, string, error) {
	if err := validateSafeFileName("sidecar name", name); err != nil {
		return "", "", err
	}
	idsCopy := make([]core.DocID, len(ids))
	for i, id := range ids {
		if !core.ValidDocID(id) {
			return "", "", fmt.Errorf("invalid doc id %d in sidecar", id)
		}
		idsCopy[i] = id
	}
	sort.Slice(idsCopy, func(i, j int) bool { return idsCopy[i] < idsCopy[j] })
	deduped := idsCopy[:0]
	for _, id := range idsCopy {
		if len(deduped) == 0 || deduped[len(deduped)-1] != id {
			deduped = append(deduped, id)
		}
	}
	data := EncodeDocIDs(deduped)
	checksum := SHA256Checksum(data)
	return name, checksum, AtomicWriteFile(filepath.Join(dir, name), data, 0o644)
}

func syncDirBestEffort(dir string) error {
	// Directory fsync is not supported uniformly across all platforms/filesystems.
	// Try it for stronger publication guarantees, but do not fail the write when
	// the platform rejects directory sync.
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	_ = d.Sync()
	return nil
}
