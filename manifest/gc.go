package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/echoface/be_indexer/v2/internal/filelock"
)

// GCOptions controls retention when cleaning up unreferenced index generations
// and orphaned temporary build directories.
type GCOptions struct {
	// KeepManifests is the minimum number of most-recent manifests (including
	// CURRENT) to keep. Values <= 0 default to 3.
	KeepManifests int
	// MinAge protects recently created unreferenced directories/files from
	// deletion. Values <= 0 default to 1 hour. Active builds holding .build.lock
	// are skipped unconditionally regardless of MinAge.
	MinAge time.Duration
	// DryRun reports what would be removed without touching the filesystem.
	DryRun bool
	// Now overrides time.Now for deterministic testing.
	Now func() time.Time
}

// GCReport summarizes paths removed (or eligible for removal under DryRun).
type GCReport struct {
	RemovedManifests []string
	RemovedFullDirs  []string
	RemovedDeltaDirs []string
	RemovedTmpDirs   []string
}

type manifestEntry struct {
	name    string
	path    string
	modTime time.Time
	gen     uint64
	m       Manifest
}

// CollectGarbage safely removes unreferenced manifests, full/delta generation
// directories, and aged orphaned tmp/building-* directories under root.
//
// Safety invariants:
//   - Acquires PUBLISH.lock so concurrent Publish/Rollback calls cannot race GC.
//   - Re-reads CURRENT inside PUBLISH.lock using ResolveManifestRef and fails
//     closed on any unreadable/corrupt manifest under manifests/.
//   - Active builders holding .build.lock inside tmp/building-* are NEVER
//     removed regardless of directory age.
func CollectGarbage(root string, opts GCOptions) (GCReport, error) {
	var report GCReport
	if root == "" {
		return report, fmt.Errorf("root is required")
	}
	keep := opts.KeepManifests
	if keep <= 0 {
		keep = 3
	}
	minAge := opts.MinAge
	if minAge <= 0 {
		minAge = time.Hour
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cutoff := nowFn().Add(-minAge)

	pubLock, err := LockPublish(root)
	if err != nil {
		return report, fmt.Errorf("lock publish: %w", err)
	}
	defer pubLock.Unlock()

	currentBytes, err := os.ReadFile(filepath.Join(root, "CURRENT"))
	if err != nil {
		return report, fmt.Errorf("read CURRENT: %w", err)
	}
	currentName, _, err := ResolveManifestRef(root, string(currentBytes))
	if err != nil {
		return report, fmt.Errorf("invalid CURRENT ref: %w", err)
	}

	manifestsDir := filepath.Join(root, "manifests")
	dirEntries, err := os.ReadDir(manifestsDir)
	if err != nil && !os.IsNotExist(err) {
		return report, err
	}

	var all []manifestEntry
	for _, de := range dirEntries {
		if de.IsDir() || strings.HasPrefix(de.Name(), ".tmp-") {
			continue
		}
		if err := validateSafeFileName("manifest file", de.Name()); err != nil {
			return report, fmt.Errorf("gc aborted: %w", err)
		}
		p := filepath.Join(manifestsDir, de.Name())
		info, err := de.Info()
		if err != nil {
			return report, fmt.Errorf("gc aborted: stat manifest %s: %w", p, err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return report, fmt.Errorf("gc aborted: read manifest %s: %w", p, err)
		}
		var m Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			return report, fmt.Errorf("gc aborted: corrupt manifest %s: %w", p, err)
		}
		if err := m.Validate(); err != nil {
			return report, fmt.Errorf("gc aborted: invalid manifest %s: %w", p, err)
		}
		all = append(all, manifestEntry{
			name:    de.Name(),
			path:    p,
			modTime: info.ModTime(),
			gen:     m.Generation,
			m:       m,
		})
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].gen != all[j].gen {
			return all[i].gen > all[j].gen
		}
		return all[i].modTime.After(all[j].modTime)
	})

	keptManifests := map[string]struct{}{}
	keptFull := map[string]struct{}{}
	keptDelta := map[string]struct{}{}

	markKeep := func(me manifestEntry) {
		keptManifests[me.name] = struct{}{}
		if me.m.Full.Path != "" {
			keptFull[filepath.Clean(filepath.Join(root, me.m.Full.Path))] = struct{}{}
		}
		for _, d := range me.m.Deltas {
			if d.Path != "" {
				keptDelta[filepath.Clean(filepath.Join(root, d.Path))] = struct{}{}
			}
		}
	}

	// Always retain CURRENT first.
	currentFound := false
	for _, me := range all {
		if me.name == currentName {
			markKeep(me)
			currentFound = true
			break
		}
	}
	if !currentFound {
		return report, fmt.Errorf("CURRENT manifest %q not found under %s", currentName, manifestsDir)
	}

	// Retain top KeepManifests newest manifests.
	for _, me := range all {
		if len(keptManifests) >= keep {
			break
		}
		markKeep(me)
	}
	// Also protect any manifest newer than cutoff (and its referenced dirs).
	for _, me := range all {
		if me.modTime.After(cutoff) {
			markKeep(me)
		}
	}

	// Remove unreferenced old manifests.
	for _, me := range all {
		if _, ok := keptManifests[me.name]; ok {
			continue
		}
		if !opts.DryRun {
			if err := os.Remove(me.path); err != nil && !os.IsNotExist(err) {
				return report, err
			}
		}
		report.RemovedManifests = append(report.RemovedManifests, me.path)
	}

	// Remove unreferenced old full / delta dirs.
	cleanDir := func(sub string, kept map[string]struct{}, dst *[]string) error {
		base := filepath.Join(root, sub)
		entries, err := os.ReadDir(base)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			p := filepath.Clean(filepath.Join(base, de.Name()))
			if _, ok := kept[p]; ok {
				continue
			}
			info, err := de.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			if !opts.DryRun {
				if err := os.RemoveAll(p); err != nil {
					return err
				}
			}
			*dst = append(*dst, p)
		}
		return nil
	}

	if err := cleanDir("full", keptFull, &report.RemovedFullDirs); err != nil {
		return report, err
	}
	if err := cleanDir("delta", keptDelta, &report.RemovedDeltaDirs); err != nil {
		return report, err
	}

	// Remove aged, unlocked orphaned tmp/building-* directories.
	tmpRoot := filepath.Join(root, "tmp")
	if entries, err := os.ReadDir(tmpRoot); err == nil {
		for _, de := range entries {
			if !de.IsDir() || !strings.HasPrefix(de.Name(), "building-") {
				continue
			}
			info, err := de.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			p := filepath.Join(tmpRoot, de.Name())
			lockPath := filepath.Join(p, filelock.BuildLockFileName)
			buildLock, acquired, err := filelock.TryLockIfExists(lockPath)
			if err != nil {
				return report, fmt.Errorf("probe build lock %s: %w", lockPath, err)
			}
			if !acquired {
				// Active builder holds the lock; skip unconditionally regardless of age.
				continue
			}
			if opts.DryRun {
				if buildLock != nil {
					_ = buildLock.Unlock()
				}
				report.RemovedTmpDirs = append(report.RemovedTmpDirs, p)
				continue
			}
			if buildLock != nil {
				_ = buildLock.Unlock()
			}
			if err := os.RemoveAll(p); err != nil {
				return report, err
			}
			report.RemovedTmpDirs = append(report.RemovedTmpDirs, p)
		}
	}
	return report, nil
}
