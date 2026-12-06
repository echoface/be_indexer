package loader

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/engine"
	"github.com/echoface/be_indexer/manifest"
)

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
	engine *engine.CompositeEngine
	full   *refFull
	refs   int32 // atomic; number of live references (holder + in-flight queries)
}

func newRefSnapshot(e *engine.CompositeEngine, full *refFull) *refSnapshot {
	return &refSnapshot{engine: e, full: full, refs: 1}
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

// UnsafeCurrent returns the currently published engine, or nil before a successful load.
// Diagnostic-only; never hold across a Reload.
func (h *Holder) UnsafeCurrent() *engine.CompositeEngine {
	if h == nil {
		return nil
	}
	rs := h.currentRef()
	if rs == nil {
		return nil
	}
	return rs.engine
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
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()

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
	if h.opts.SegmentLoad > SegmentLoadMmapTrustPublished {
		return fmt.Errorf("unknown segment load mode %d", h.opts.SegmentLoad)
	}

	m, err := readManifestAt(h.root, manifestRef)
	if err != nil {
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
			return fmt.Errorf("load full: %w", err)
		}
		nextFull = newRefFull(fp, fe)
	}

	deltaEngines, changedDocs, deletedDocs, err := loadDeltas(ctx, h.root, h.fields, m.Deltas, h.opts)
	if err != nil {
		nextFull.release()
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
	ce := engine.NewCompositeEngine(snapshot)
	newRef := newRefSnapshot(ce, nextFull)

	h.cur.Store(newRef)
	h.currentManifestRef = manifestRef
	if old != nil {
		old.retire()
	}
	return nil
}

func (h *Holder) Retrieve(queries core.Assignments, opts ...core.QueryOption) (*core.BitmapDocSet, error) {
	rs := h.acquire()
	if rs == nil {
		return core.NewBitmapDocSet(), nil
	}
	defer rs.release()
	return rs.engine.Retrieve(queries, opts...)
}

func (h *Holder) RetrieveWithCollector(queries core.Assignments, collector core.ResultCollector, opts ...core.QueryOption) error {
	if collector == nil {
		return core.ErrNilResultCollector
	}
	rs := h.acquire()
	if rs == nil {
		return nil
	}
	defer rs.release()
	return rs.engine.RetrieveWithCollector(queries, collector, opts...)
}

// SetScoreSource publishes scores independently of index reloads.
func (h *Holder) SetScoreSource(scores core.ScoreSource) { h.scores.Store(scores) }

// ScoreSource returns the currently published score snapshot, or nil if unset.
func (h *Holder) ScoreSource() core.ScoreSource { return h.scores.Snapshot() }

func (h *Holder) RetrieveTopK(queries core.Assignments, k int, scores core.ScoreSource, opts ...core.QueryOption) ([]core.ScoredDoc, error) {
	if k <= 0 {
		return nil, nil
	}
	rs := h.acquire()
	if rs == nil {
		return nil, nil
	}
	defer rs.release()
	if scores == nil {
		scores = h.scores.Snapshot()
	}
	return rs.engine.RetrieveTopK(queries, k, scores, opts...)
}

func (h *Holder) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	prev := h.cur.Load()
	if prev == nil {
		return nil
	}
	rs, _ := prev.(*refSnapshot)
	if rs == nil {
		return nil
	}
	h.cur.Store((*refSnapshot)(nil))
	h.currentManifestRef = ""
	rs.retire()
	return nil
}
