package loader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/engine"
	"github.com/echoface/be_indexer/v2/manifest"
)

// ErrHolderClosed is returned by Holder methods after Close().
var ErrHolderClosed = errors.New("index holder is closed")

// refFull wraps an immutable FullEngine with its own reference count so
// consecutive delta-only reloads reuse the exact same mmap'd FullEngine without
// re-reading, re-hashing, or re-mapping gigabytes of unchanged full segments.
type refFull struct {
	fingerprint string
	engine      *engine.BooleanEngine
	refs        int32 // atomic; number of live snapshots referencing this full engine
}

func newRefFull(fingerprint string, e *engine.BooleanEngine) *refFull {
	return &refFull{fingerprint: fingerprint, engine: e, refs: 1}
}

func (rf *refFull) tryRetain() bool {
	for {
		n := atomic.LoadInt32(&rf.refs)
		if n <= 0 {
			return false
		}
		if atomic.CompareAndSwapInt32(&rf.refs, n, n+1) {
			return true
		}
	}
}

func (rf *refFull) release() {
	if atomic.AddInt32(&rf.refs, -1) == 0 {
		_ = rf.engine.Close()
	}
}

// fullFingerprint uniquely identifies an immutable FullIndexDescriptor and load mode.
func fullFingerprint(full manifest.FullIndexDescriptor, opts Options) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "mode=%d|gen=%d|wm=%d|path=%s", opts.SegmentLoad, full.Generation, full.SnapshotWatermark, full.Path)
	for _, seg := range full.Segments {
		fmt.Fprintf(&sb, "|%d:%s:%d:%s", seg.SegmentID, seg.File, seg.Size, seg.Checksum)
	}
	return sb.String()
}

// refSnapshot wraps a published CompositeEngine with a reference count so a
// superseded snapshot closes its delta engines and drops its refFull reference
// as soon as the last in-flight query finishes.
type refSnapshot struct {
	engine   *engine.CompositeEngine
	full     *refFull
	manifest manifest.Manifest
	refs     int32 // atomic; number of live references (holder + in-flight queries)
}

func newRefSnapshot(e *engine.CompositeEngine, full *refFull, m manifest.Manifest) *refSnapshot {
	return &refSnapshot{engine: e, full: full, manifest: cloneManifest(m), refs: 1}
}

func cloneManifest(m manifest.Manifest) manifest.Manifest {
	if len(m.Fields) > 0 {
		fields := make(core.Schema, len(m.Fields))
		for k, v := range m.Fields {
			fields[k] = v
		}
		m.Fields = fields
	}
	if len(m.Full.Segments) > 0 {
		segs := make([]manifest.SegmentDescriptor, len(m.Full.Segments))
		copy(segs, m.Full.Segments)
		m.Full.Segments = segs
	}
	if len(m.Deltas) > 0 {
		deltas := make([]manifest.DeltaIndexDescriptor, len(m.Deltas))
		for i, d := range m.Deltas {
			if len(d.Segments) > 0 {
				segs := make([]manifest.SegmentDescriptor, len(d.Segments))
				copy(segs, d.Segments)
				d.Segments = segs
			}
			deltas[i] = d
		}
		m.Deltas = deltas
	}
	return m
}

func (rs *refSnapshot) tryAcquire() bool {
	for {
		n := atomic.LoadInt32(&rs.refs)
		if n <= 0 {
			return false
		}
		if atomic.CompareAndSwapInt32(&rs.refs, n, n+1) {
			return true
		}
	}
}

func (rs *refSnapshot) release() {
	if atomic.AddInt32(&rs.refs, -1) == 0 {
		if snap := rs.engine.Snapshot(); snap != nil {
			for _, de := range snap.DeltaEngines {
				_ = de.Close()
			}
		}
		if rs.full != nil {
			rs.full.release()
		}
	}
}

func (rs *refSnapshot) retire() {
	rs.release()
}

// Holder owns the current immutable index snapshot and supports atomic reloads.
//
// When a new manifest references the exact same immutable FullIndexDescriptor
// (the common case for frequent delta refreshes), Holder retains and reuses the
// existing FullEngine instead of re-verifying and re-mapping full segments.
type Holder struct {
	scores             core.AtomicScoreSource
	root               string
	fields             core.Schema
	opts               Options
	mu                 sync.Mutex
	closed             atomic.Bool
	currentManifestRef string       // guarded by mu
	cur                atomic.Value // *refSnapshot
	fullLoadCount      atomic.Int64
	fullReuseCount     atomic.Int64
}

// NewHolder loads the initial index and returns a reloadable holder.
func NewHolder(root string, fields core.Schema, opts Options) (*Holder, error) {
	h := &Holder{root: root, fields: fields, opts: opts}
	if err := h.Reload(); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Holder) currentRef() *refSnapshot {
	v := h.cur.Load()
	if v == nil {
		return nil
	}
	rs, _ := v.(*refSnapshot)
	return rs
}

func (h *Holder) acquire() *refSnapshot {
	for {
		rs := h.currentRef()
		if rs == nil {
			return nil
		}
		if rs.tryAcquire() {
			return rs
		}
	}
}

// UnsafeCurrent returns the currently published engine, or nil before load or after Close.
// Diagnostic-only; never hold across a Reload.
func (h *Holder) UnsafeCurrent() *engine.CompositeEngine {
	if h == nil || h.closed.Load() {
		return nil
	}
	rs := h.currentRef()
	if rs == nil {
		return nil
	}
	return rs.engine
}

// Manifest returns a defensive copy of the currently loaded snapshot manifest,
// or a zero Manifest if unloaded or closed.
func (h *Holder) Manifest() manifest.Manifest {
	if h == nil || h.closed.Load() {
		return manifest.Manifest{}
	}
	rs := h.acquire()
	if rs == nil {
		return manifest.Manifest{}
	}
	defer rs.release()
	return cloneManifest(rs.manifest)
}

// Generation returns the active generation number, or 0 if unloaded or closed.
func (h *Holder) Generation() uint64 {
	if h == nil || h.closed.Load() {
		return 0
	}
	rs := h.acquire()
	if rs == nil {
		return 0
	}
	defer rs.release()
	return rs.manifest.Generation
}

// FullLoadCount returns how many times the full index was loaded from disk.
func (h *Holder) FullLoadCount() int64 { return h.fullLoadCount.Load() }

// FullReuseCount returns how many delta-only reloads reused an unchanged full index.
func (h *Holder) FullReuseCount() int64 { return h.fullReuseCount.Load() }

// Reload atomically publishes a newly loaded engine and retires the previous snapshot.
func (h *Holder) Reload() error {
	return h.ReloadContext(context.Background())
}

// ReloadContext is the context-aware counterpart of Reload.
func (h *Holder) ReloadContext(ctx context.Context) error {
	if h == nil || h.closed.Load() {
		return ErrHolderClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed.Load() {
		return ErrHolderClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.opts.SegmentLoad > SegmentLoadMmapTrustPublished {
		return fmt.Errorf("unknown segment load mode %d", h.opts.SegmentLoad)
	}

	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		manifestRef, err := ReadCurrentManifestRef(h.root)
		if err != nil {
			return err
		}
		if manifestRef == h.currentManifestRef && h.currentRef() != nil {
			return nil
		}

		m, err := readManifestAt(h.root, manifestRef)
		if err != nil {
			if attempt == 0 && errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
				continue
			}
			return err
		}
		if err := m.Validate(); err != nil {
			return err
		}
		if err := validateManifestSchemaCompatibility(m, h.fields); err != nil {
			return err
		}

		old := h.currentRef()
		fp := fullFingerprint(m.Full, h.opts)

		var nextFull *refFull
		reusedFull := false
		if old != nil && old.full != nil && old.full.fingerprint == fp && old.full.tryRetain() {
			nextFull = old.full
			reusedFull = true
		} else {
			fe, err := loadFullEngine(ctx, h.root, h.fields, m.Full, h.opts)
			if err != nil {
				if attempt == 0 && errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
					continue
				}
				return fmt.Errorf("load full: %w", err)
			}
			nextFull = newRefFull(fp, fe)
		}

		deltaEngines, changedDocs, deletedDocs, err := loadDeltas(ctx, h.root, h.fields, m.Deltas, h.opts)
		if err != nil {
			nextFull.release()
			if attempt == 0 && errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
				continue
			}
			return fmt.Errorf("load deltas: %w", err)
		}

		if reusedFull {
			h.fullReuseCount.Add(1)
		} else {
			h.fullLoadCount.Add(1)
		}

		snapshot := &engine.IndexSnapshot{
			Generation:   m.Generation,
			FullEngine:   nextFull.engine,
			DeltaEngines: deltaEngines,
			ChangedDocs:  changedDocs,
			DeletedDocs:  deletedDocs,
		}
		ce := engine.NewCompositeEngineWithScoreSource(snapshot, &h.scores)
		newRef := newRefSnapshot(ce, nextFull, m)

		h.cur.Store(newRef)
		h.currentManifestRef = manifestRef
		if old != nil {
			old.retire()
		}
		return nil
	}
	return fmt.Errorf("reload failed after retry")
}

func (h *Holder) Retrieve(queries core.Assignments, opts ...core.QueryOption) (*core.BitmapDocSet, error) {
	if h == nil || h.closed.Load() {
		return nil, ErrHolderClosed
	}
	rs := h.acquire()
	if rs == nil {
		return nil, ErrHolderClosed
	}
	defer rs.release()
	return rs.engine.Retrieve(queries, opts...)
}

func (h *Holder) RetrieveWithCollector(queries core.Assignments, collector core.ResultCollector, opts ...core.QueryOption) error {
	if collector == nil {
		return core.ErrNilResultCollector
	}
	if h == nil || h.closed.Load() {
		return ErrHolderClosed
	}
	rs := h.acquire()
	if rs == nil {
		return ErrHolderClosed
	}
	defer rs.release()
	return rs.engine.RetrieveWithCollector(queries, collector, opts...)
}

// SetScoreSource publishes scores independently of index reloads.
func (h *Holder) SetScoreSource(scores core.ScoreSource) {
	if h != nil {
		h.scores.Store(scores)
	}
}

// ScoreSource returns the currently published score snapshot, or nil if unset.
func (h *Holder) ScoreSource() core.ScoreSource {
	if h == nil {
		return nil
	}
	return h.scores.Snapshot()
}

func (h *Holder) RetrieveTopK(queries core.Assignments, k int, scores core.ScoreSource, opts ...core.QueryOption) ([]core.ScoredDoc, error) {
	if h == nil || h.closed.Load() {
		return nil, ErrHolderClosed
	}
	if k <= 0 {
		return nil, nil
	}
	rs := h.acquire()
	if rs == nil {
		return nil, ErrHolderClosed
	}
	defer rs.release()
	if scores == nil {
		scores = h.scores.Snapshot()
	}
	return rs.engine.RetrieveTopK(queries, k, scores, opts...)
}

func (h *Holder) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed.Store(true)
	prev := h.cur.Load()
	if prev == nil {
		h.currentManifestRef = ""
		return nil
	}
	rs, _ := prev.(*refSnapshot)
	h.cur.Store((*refSnapshot)(nil))
	h.currentManifestRef = ""
	if rs != nil {
		rs.retire()
	}
	return nil
}
