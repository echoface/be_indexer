package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// GCOptions controls retention when cleaning up unreferenced index generations
// and orphaned temporary build directories.
type GCOptions struct {
	// KeepManifests is the minimum number of most-recent manifests (including
	// CURRENT) to keep. Values <= 0 default to 3.
	KeepManifests int
	// MinAge protects recently created directories/files (e.g. an in-progress
	// build or concurrent publish) from deletion. Values <= 0 default to 1 hour.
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

// GCGenerations safely removes unreferenced manifests, full/delta generation
// directories, and aged orphaned tmp/building-* directories under root.
//
// Invariants:
//   - The manifest referenced by CURRENT and all its referenced full/delta
//     directories are NEVER removed.
//   - The newest KeepManifests manifests (ordered by Generation desc, then modTime)
//     and every full/delta directory they reference are kept.
//   - Unreferenced entries newer than MinAge are skipped so active builds or
//     in-flight publishers are never raced.
func GCGenerations(root string, opts GCOptions) (GCReport, error) {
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

	currentBytes, err := os.ReadFile(filepath.Join(root, "CURRENT"))
	if err != nil {
		return report, fmt.Errorf("read CURRENT: %w", err)
	}
	currentRef := strings.TrimSpace(string(currentBytes))
	if currentRef == "" {
		return report, fmt.Errorf("CURRENT is empty")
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
		p := filepath.Join(manifestsDir, de.Name())
		info, err := de.Info()
		if err != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var m Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			continue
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
		if me.name == currentRef || filepath.Join("manifests", me.name) == filepath.Clean(currentRef) {
			markKeep(me)
			currentFound = true
			break
		}
	}
	if !currentFound {
		return report, fmt.Errorf("CURRENT manifest %q not found under %s", currentRef, manifestsDir)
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

	// Remove aged orphaned tmp/building-* directories.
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
			if !opts.DryRun {
				if err := os.RemoveAll(p); err != nil {
					return report, err
				}
			}
			report.RemovedTmpDirs = append(report.RemovedTmpDirs, p)
		}
	}
	return report, nil
}
