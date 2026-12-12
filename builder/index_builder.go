package builder

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/RoaringBitmap/roaring/roaring64"
	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/internal/filelock"
	"github.com/echoface/be_indexer/manifest"
	"github.com/echoface/be_indexer/parser"
	"github.com/echoface/be_indexer/segment"
)

const (
	defaultManifestVersion = 1
	defaultPostingEncoding = "conjid64-entryid64-v6"
	segmentWriteBufSize    = 256 * 1024
)

// ErrGenerationExists is returned by NewFullIndexBuilder / NewDeltaIndexBuilder
// when the target generation directory already exists.
var ErrGenerationExists = fmt.Errorf("target generation directory already exists")

// ErrBuilderClosed is returned by AddDocument/AddMutation/Build after the
// builder has been closed, poisoned by a fatal error, or already built.
var ErrBuilderClosed = fmt.Errorf("index builder is closed")

// ErrTooManyChangedDocs is returned by DeltaIndexBuilder.AddMutation when the
// compacted unique changed DocID count exceeds the configured MaxChangedDocs limit.
var ErrTooManyChangedDocs = fmt.Errorf("delta changed doc count exceeds MaxChangedDocs")

// BuildDirectoryOptions controls on-disk full/delta artifact generation.
type BuildDirectoryOptions struct {
	// MaxDocsPerSegment limits how many docs are built into one segment.
	// <= 0 means "no limit".
	MaxDocsPerSegment int
	// MaxSpillBufferBytes sets the approximate in-memory byte budget (keys +
	// EntryIDs) per field collector before spilling sorted runs to disk.
	// <= 0 uses segment.DefaultMaxSpillBufferBytes (64 MiB).
	MaxSpillBufferBytes int64
	// MaxWildcardEntriesInMemory limits K=0 wildcard entries held before spilling
	// sorted sidecar runs during streaming builds. <= 0 uses default (1,000,000).
	MaxWildcardEntriesInMemory int
	// BuilderVersion is copied into SnapshotManifestRequest by callers that want
	// to expose the offline builder version in manifest metadata.
	BuilderVersion string
	// IgnoreUnindexedFields tolerates documents referencing fields absent from
	// the schema. Default (false) fails the build.
	IgnoreUnindexedFields bool
	// PostingEncoding selects the default physical posting list encoding for
	// generated segments. Zero value (PostingEncodingRaw) preserves explicit
	// opt-in; PostingEncodingBlock128 compresses lists with count >= 128.
	PostingEncoding segment.PostingEncoding
	// FieldPostingEncodings optionally overrides PostingEncoding per field
	// without affecting core.Schema or SchemaHash.
	FieldPostingEncodings map[core.FieldName]segment.PostingEncoding
}

func (o BuildDirectoryOptions) normalizeOptions() NormalizeOptions {
	return NormalizeOptions{IgnoreUnindexedFields: o.IgnoreUnindexedFields}
}

// BuildFailMode controls how the builder reacts to per-document / per-mutation
// (isolatable) validation errors.
type BuildFailMode int

const (
	FailFast BuildFailMode = iota
	FailSkip
)

// FullIndexBuildOption configures a FullIndexBuilder.
type FullIndexBuildOption struct {
	Root              string
	Generation        uint64
	SnapshotWatermark uint64
	Fields            core.Schema
	Options           BuildDirectoryOptions
	FailMode          BuildFailMode
	OnSkip            func(docID core.DocID, err error)
}

// DeltaIndexBuildOption configures a DeltaIndexBuilder.
type DeltaIndexBuildOption struct {
	Root                   string
	Generation             uint64
	FromWatermarkExclusive uint64
	ToWatermarkInclusive   uint64
	Fields                 core.Schema
	Options                BuildDirectoryOptions
	FailMode               BuildFailMode
	MaxChangedDocs         int
	OnSkip                 func(docID core.DocID, err error)
}

// PublishRequest describes a full+delta snapshot generation to publish.
type PublishRequest struct {
	IndexName      string
	Generation     uint64
	Fields         core.Schema
	BuilderVersion string
	Full           manifest.FullIndexDescriptor
	Deltas         []manifest.DeltaIndexDescriptor
}

// SnapshotManifestRequest describes a complete publishable snapshot manifest.
type SnapshotManifestRequest struct {
	IndexName       string
	Generation      uint64
	Fields          core.Schema
	FormatVersion   string
	PostingEncoding string
	BuilderVersion  string
	Full            manifest.FullIndexDescriptor
	Deltas          []manifest.DeltaIndexDescriptor
}

type builderState int

const (
	stateAccepting builderState = iota
	statePoisoned
	stateBuilt
	stateClosed
)

// countingWriter tracks total bytes written to compute segment Size in one pass.
type countingWriter struct {
	w io.Writer
	n uint64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += uint64(n)
	return n, err
}

// segmentBuild holds the per-segment streaming builder, buffered+hashing writer,
// and wildcard accumulator. Writing computes the whole-file SHA-256 and exact
// byte size in a single pass with zero post-write disk re-read.
type segmentBuild struct {
	tmpFile  *os.File
	tmpName  string
	bw       *bufio.Writer
	hasher   hash.Hash
	counter  *countingWriter
	sb       *segment.SegmentBuilder
	wildAcc  *entryRunAccumulator
	docCount int
	minDoc   core.DocID
	maxDoc   core.DocID
}

func startStreamingSegment(tmpDir string, segIdx int, codec *parser.SchemaCodec, opts BuildDirectoryOptions) (*segmentBuild, error) {
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(tmpDir, ".segment-*.tmp")
	if err != nil {
		return nil, err
	}
	wildAcc := newEntryRunAccumulator(
		filepath.Join(tmpDir, ".wildcard-runs", fmt.Sprintf("segment-%06d", segIdx)),
		opts.MaxWildcardEntriesInMemory,
	)
	maxBytes := opts.MaxSpillBufferBytes
	if maxBytes <= 0 {
		maxBytes = segment.DefaultMaxSpillBufferBytes
	}
	bw := bufio.NewWriterSize(tmp, segmentWriteBufSize)
	hasher := sha256.New()
	counter := &countingWriter{w: io.MultiWriter(bw, hasher)}

	sb, err := segment.NewSegmentBuilder(counter, segment.SegmentBuilderOptions{
		MaxBufferBytes:        maxBytes,
		TmpDir:                filepath.Join(tmpDir, ".runs"),
		PostingEncoding:       opts.PostingEncoding,
		FieldPostingEncodings: opts.FieldPostingEncodings,
	})
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		wildAcc.Cleanup()
		return nil, err
	}
	for _, fc := range codec.Fields() {
		if err := sb.AddField(fc.Field, fc.Option); err != nil {
			seg := &segmentBuild{tmpFile: tmp, tmpName: tmp.Name(), sb: sb, wildAcc: wildAcc}
			seg.abort()
			return nil, err
		}
	}
	return &segmentBuild{
		tmpFile: tmp,
		tmpName: tmp.Name(),
		bw:      bw,
		hasher:  hasher,
		counter: counter,
		sb:      sb,
		wildAcc: wildAcc,
	}, nil
}

func (s *segmentBuild) finish(tmpDir string, segIdx int) (manifest.SegmentDescriptor, error) {
	file := fmt.Sprintf("segment-%06d.bei", segIdx)
	path := filepath.Join(tmpDir, file)

	s.sb.SetDocCount(s.docCount)
	wildFile, _, err := s.wildAcc.WriteSidecar(tmpDir, fmt.Sprintf(".segment-%06d-wildcards.bin", segIdx))
	if err != nil {
		s.abort()
		return manifest.SegmentDescriptor{}, err
	}
	wildPath := filepath.Join(tmpDir, wildFile)
	s.sb.SetWildcardsBlockFile(wildPath)

	if err := s.sb.Write(); err != nil {
		_ = os.Remove(wildPath)
		s.abort()
		return manifest.SegmentDescriptor{}, err
	}
	if err := s.bw.Flush(); err != nil {
		_ = os.Remove(wildPath)
		s.abort()
		return manifest.SegmentDescriptor{}, err
	}
	if err := s.tmpFile.Sync(); err != nil {
		_ = os.Remove(wildPath)
		s.abort()
		return manifest.SegmentDescriptor{}, err
	}
	if err := s.tmpFile.Close(); err != nil {
		_ = os.Remove(wildPath)
		s.wildAcc.Cleanup()
		return manifest.SegmentDescriptor{}, err
	}
	s.tmpFile = nil
	_ = os.Remove(wildPath)
	s.wildAcc.Cleanup()

	if err := os.Rename(s.tmpName, path); err != nil {
		return manifest.SegmentDescriptor{}, err
	}
	_ = manifest.SyncDirBestEffort(tmpDir)

	checksum := "sha256:" + hex.EncodeToString(s.hasher.Sum(nil))
	return manifest.SegmentDescriptor{
		SegmentID: uint32(segIdx),
		File:      file,
		Size:      s.counter.n,
		Checksum:  checksum,
		DocCount:  uint64(s.docCount),
		MinDocID:  int64(s.minDoc),
		MaxDocID:  int64(s.maxDoc),
	}, nil
}

func (s *segmentBuild) abort() {
	if s.sb != nil {
		_ = s.sb.Close()
	}
	if s.tmpFile != nil {
		_ = s.tmpFile.Close()
		_ = os.Remove(s.tmpName)
		s.tmpFile = nil
	}
	if s.wildAcc != nil {
		s.wildAcc.Cleanup()
	}
}

// --------------------------------------------------------------------------------
// FullIndexBuilder — push model, streaming full index directory build.
// --------------------------------------------------------------------------------

type FullIndexBuilder struct {
	opt       FullIndexBuildOption
	codec     *parser.SchemaCodec
	relPath   string
	finalDir  string
	tmpDir    string
	buildLock *filelock.Lock

	maxDocsPerSegment int

	segIdx    int
	curSeg    *segmentBuild
	segments  []manifest.SegmentDescriptor
	docCount  int
	skipped   int
	state     builderState
	fatalErr  error
	closeOnce bool

	seenDocs *roaring64.Bitmap
}

func NewFullIndexBuilder(opt FullIndexBuildOption) (*FullIndexBuilder, error) {
	if opt.Root == "" {
		return nil, fmt.Errorf("root is required")
	}
	if opt.Generation == 0 {
		return nil, fmt.Errorf("generation is required")
	}
	if len(opt.Fields) == 0 {
		return nil, fmt.Errorf("fields are required")
	}
	codec, err := parser.NewSchemaCodec(opt.Fields)
	if err != nil {
		return nil, err
	}
	if err := validateCodecContainers(codec); err != nil {
		return nil, err
	}
	if err := validatePostingEncodingOptions(codec, opt.Options.PostingEncoding, opt.Options.FieldPostingEncodings); err != nil {
		return nil, err
	}

	relPath := filepath.ToSlash(filepath.Join("full", generationDir("full", opt.Generation)))
	finalDir := filepath.Join(opt.Root, relPath)
	if err := ensureGenerationAbsent(finalDir); err != nil {
		return nil, err
	}
	tmpDir, buildLock, err := makeBuildTmpDir(opt.Root, "building-full", opt.Generation)
	if err != nil {
		return nil, err
	}

	maxDocs := opt.Options.MaxDocsPerSegment
	if maxDocs <= 0 {
		maxDocs = int(^uint(0) >> 1)
	}

	return &FullIndexBuilder{
		opt:               opt,
		codec:             codec,
		relPath:           relPath,
		finalDir:          finalDir,
		tmpDir:            tmpDir,
		buildLock:         buildLock,
		maxDocsPerSegment: maxDocs,
		state:             stateAccepting,
		seenDocs:          roaring64.New(),
	}, nil
}

func (b *FullIndexBuilder) AddDocument(doc *core.Document) error {
	if b.state != stateAccepting {
		return ErrBuilderClosed
	}
	if doc == nil {
		return b.handleDocError(0, fmt.Errorf("nil document"))
	}

	encoded, err := encodeDocument(b.codec, doc, b.opt.Options.normalizeOptions())
	if err != nil {
		return b.handleDocError(doc.ID, err)
	}

	if b.seenDocs.Contains(docIDKey(doc.ID)) {
		return b.handleDocError(doc.ID, fmt.Errorf("duplicate doc id %d in full build", doc.ID))
	}

	if b.curSeg == nil {
		seg, err := startStreamingSegment(b.tmpDir, b.segIdx, b.codec, b.opt.Options)
		if err != nil {
			return b.fatal(err)
		}
		b.curSeg = seg
	}

	if err := commitEncodedDoc(b.curSeg.sb, encoded); err != nil {
		return b.fatal(err)
	}
	if err := b.curSeg.wildAcc.Add(encoded.wildcards); err != nil {
		return b.fatal(err)
	}
	b.seenDocs.Add(docIDKey(doc.ID))

	if b.curSeg.docCount == 0 {
		b.curSeg.minDoc, b.curSeg.maxDoc = doc.ID, doc.ID
	} else {
		if doc.ID < b.curSeg.minDoc {
			b.curSeg.minDoc = doc.ID
		}
		if doc.ID > b.curSeg.maxDoc {
			b.curSeg.maxDoc = doc.ID
		}
	}
	b.curSeg.docCount++
	b.docCount++

	if b.curSeg.docCount >= b.maxDocsPerSegment {
		if err := b.finishCurrentSegment(); err != nil {
			return b.fatal(err)
		}
	}
	return nil
}

func docIDKey(id core.DocID) uint64 { return uint64(id) }

func (b *FullIndexBuilder) Build() (manifest.FullIndexDescriptor, error) {
	if b.state != stateAccepting {
		if b.state == statePoisoned {
			return manifest.FullIndexDescriptor{}, b.fatalErr
		}
		return manifest.FullIndexDescriptor{}, ErrBuilderClosed
	}

	if b.curSeg != nil {
		if err := b.finishCurrentSegment(); err != nil {
			return manifest.FullIndexDescriptor{}, b.fatal(err)
		}
	}

	if len(b.segments) == 0 {
		return manifest.FullIndexDescriptor{}, b.fatal(fmt.Errorf("full documents are required"))
	}

	if err := publishBuiltDir(b.opt.Root, b.tmpDir, b.finalDir, b.buildLock); err != nil {
		return manifest.FullIndexDescriptor{}, b.fatal(err)
	}
	b.buildLock = nil
	b.state = stateBuilt

	return manifest.FullIndexDescriptor{
		Generation:        b.opt.Generation,
		SnapshotWatermark: b.opt.SnapshotWatermark,
		Path:              b.relPath,
		Segments:          b.segments,
	}, nil
}

func (b *FullIndexBuilder) releaseBuildLock() {
	if b.buildLock != nil {
		_ = b.buildLock.Unlock()
		b.buildLock = nil
	}
}

func (b *FullIndexBuilder) Close() error {
	if b.closeOnce {
		return nil
	}
	b.closeOnce = true
	if b.curSeg != nil {
		b.curSeg.abort()
		b.curSeg = nil
	}
	if b.state == stateBuilt {
		b.releaseBuildLock()
		return nil
	}
	if b.state == stateAccepting {
		b.state = stateClosed
	}
	b.releaseBuildLock()
	return os.RemoveAll(b.tmpDir)
}

func (b *FullIndexBuilder) SkippedCount() int { return b.skipped }

func (b *FullIndexBuilder) handleDocError(docID core.DocID, err error) error {
	if b.opt.FailMode == FailSkip {
		b.skipped++
		if b.opt.OnSkip != nil {
			b.opt.OnSkip(docID, err)
		}
		return nil
	}
	return b.fatal(err)
}

func (b *FullIndexBuilder) fatal(err error) error {
	b.state = statePoisoned
	b.fatalErr = err
	if b.curSeg != nil {
		b.curSeg.abort()
		b.curSeg = nil
	}
	b.releaseBuildLock()
	_ = os.RemoveAll(b.tmpDir)
	return err
}

func (b *FullIndexBuilder) finishCurrentSegment() error {
	seg := b.curSeg
	if seg == nil {
		return nil
	}
	b.curSeg = nil
	if seg.docCount == 0 {
		seg.abort()
		return nil
	}
	desc, err := seg.finish(b.tmpDir, b.segIdx)
	if err != nil {
		return err
	}
	b.segments = append(b.segments, desc)
	b.segIdx++
	return nil
}

// --------------------------------------------------------------------------------
// DeltaIndexBuilder — push model, delta index directory build.
// --------------------------------------------------------------------------------

type DeltaIndexBuilder struct {
	opt       DeltaIndexBuildOption
	codec     *parser.SchemaCodec
	relPath   string
	finalDir  string
	latest    map[core.DocID]Mutation
	skipped   int
	state     builderState
	fatalErr  error
	closeOnce bool
}

func NewDeltaIndexBuilder(opt DeltaIndexBuildOption) (*DeltaIndexBuilder, error) {
	if opt.Root == "" {
		return nil, fmt.Errorf("root is required")
	}
	if opt.Generation == 0 {
		return nil, fmt.Errorf("generation is required")
	}
	if opt.ToWatermarkInclusive <= opt.FromWatermarkExclusive {
		return nil, fmt.Errorf("invalid delta watermark range")
	}
	if len(opt.Fields) == 0 {
		return nil, fmt.Errorf("fields are required")
	}
	codec, err := parser.NewSchemaCodec(opt.Fields)
	if err != nil {
		return nil, err
	}
	if err := validateCodecContainers(codec); err != nil {
		return nil, err
	}
	if err := validatePostingEncodingOptions(codec, opt.Options.PostingEncoding, opt.Options.FieldPostingEncodings); err != nil {
		return nil, err
	}
	relPath := filepath.ToSlash(filepath.Join("delta", generationDir("delta", opt.Generation)))
	finalDir := filepath.Join(opt.Root, relPath)
	if err := ensureGenerationAbsent(finalDir); err != nil {
		return nil, err
	}
	return &DeltaIndexBuilder{
		opt:      opt,
		codec:    codec,
		relPath:  relPath,
		finalDir: finalDir,
		latest:   make(map[core.DocID]Mutation),
		state:    stateAccepting,
	}, nil
}

func (b *DeltaIndexBuilder) handleMutationError(docID core.DocID, err error) error {
	if b.opt.FailMode == FailSkip {
		b.skipped++
		if b.opt.OnSkip != nil {
			b.opt.OnSkip(docID, err)
		}
		return nil
	}
	b.state = statePoisoned
	b.fatalErr = err
	return err
}

func (b *DeltaIndexBuilder) AddMutation(m Mutation) error {
	if b.state != stateAccepting {
		return ErrBuilderClosed
	}
	if err := validateMutation(m); err != nil {
		return b.handleMutationError(m.DocID, err)
	}
	if m.Op == MutationUpsert {
		if _, err := encodeDocument(b.codec, m.Document, b.opt.Options.normalizeOptions()); err != nil {
			return b.handleMutationError(m.DocID, err)
		}
	}
	prev, exists := b.latest[m.DocID]
	if !exists && b.opt.MaxChangedDocs > 0 && len(b.latest) >= b.opt.MaxChangedDocs {
		b.state = statePoisoned
		b.fatalErr = ErrTooManyChangedDocs
		return ErrTooManyChangedDocs
	}
	if !exists || m.Version >= prev.Version {
		if m.Op == MutationUpsert {
			docCopy := *m.Document
			docCopy.Version = m.Version
			m.Document = &docCopy
		} else {
			m.Document = nil
		}
		b.latest[m.DocID] = m
	}
	return nil
}

// Build compacts mutations into a delta plan and streams upsert segments to disk
// honoring BuildDirectoryOptions (MaxDocsPerSegment, MaxSpillBufferBytes,
// MaxWildcardEntriesInMemory, IgnoreUnindexedFields).
func (b *DeltaIndexBuilder) Build() (manifest.DeltaIndexDescriptor, error) {
	if b.state != stateAccepting {
		if b.state == statePoisoned {
			return manifest.DeltaIndexDescriptor{}, b.fatalErr
		}
		return manifest.DeltaIndexDescriptor{}, ErrBuilderClosed
	}

	plan := buildDeltaPlanFromMap(b.latest)

	tmpDir, buildLock, err := makeBuildTmpDir(b.opt.Root, "building-delta", b.opt.Generation)
	if err != nil {
		b.state = statePoisoned
		b.fatalErr = err
		return manifest.DeltaIndexDescriptor{}, err
	}
	fail := func(e error) (manifest.DeltaIndexDescriptor, error) {
		b.state = statePoisoned
		b.fatalErr = e
		if buildLock != nil {
			_ = buildLock.Unlock()
			buildLock = nil
		}
		_ = os.RemoveAll(tmpDir)
		return manifest.DeltaIndexDescriptor{}, e
	}

	segments, err := buildStreamingSegmentsToDir(tmpDir, b.codec, plan.Documents, b.opt.Options)
	if err != nil {
		return fail(err)
	}
	changedFile, changedChecksum, err := manifest.WriteDocIDsSidecar(tmpDir, "changed_docs.bin", plan.ChangedDocs)
	if err != nil {
		return fail(err)
	}
	deletedFile, deletedChecksum, err := manifest.WriteDocIDsSidecar(tmpDir, "deleted_docs.bin", plan.DeletedDocs)
	if err != nil {
		return fail(err)
	}
	if err := publishBuiltDir(b.opt.Root, tmpDir, b.finalDir, buildLock); err != nil {
		return fail(err)
	}
	buildLock = nil
	b.latest = nil
	b.state = stateBuilt

	return manifest.DeltaIndexDescriptor{
		Generation:             b.opt.Generation,
		FromWatermarkExclusive: b.opt.FromWatermarkExclusive,
		ToWatermarkInclusive:   b.opt.ToWatermarkInclusive,
		Path:                   b.relPath,
		Segments:               segments,
		ChangedDocsFile:        changedFile,
		ChangedDocsChecksum:    changedChecksum,
		DeletedDocsFile:        deletedFile,
		DeletedDocsChecksum:    deletedChecksum,
		ChangedDocCount:        uint64(len(plan.ChangedDocs)),
		DeletedDocCount:        uint64(len(plan.DeletedDocs)),
	}, nil
}

func (b *DeltaIndexBuilder) Close() error {
	if b.closeOnce {
		return nil
	}
	b.closeOnce = true
	b.latest = nil
	if b.state == stateAccepting {
		b.state = stateClosed
	}
	return nil
}

func (b *DeltaIndexBuilder) SkippedCount() int { return b.skipped }

// --------------------------------------------------------------------------------
// Snapshot manifest
// --------------------------------------------------------------------------------

// Publish builds a validated snapshot manifest, checks that all referenced
// full/delta artifacts exist under root, creates manifests/manifest-XXXXXX.json,
// and atomically updates CURRENT under PUBLISH.lock.
func Publish(root string, req PublishRequest) (manifest.Manifest, error) {
	if root == "" {
		return manifest.Manifest{}, fmt.Errorf("index root is required")
	}
	if req.Generation == 0 {
		return manifest.Manifest{}, fmt.Errorf("generation is required")
	}
	m, err := NewSnapshotManifest(SnapshotManifestRequest{
		IndexName:      req.IndexName,
		Generation:     req.Generation,
		Fields:         req.Fields,
		BuilderVersion: req.BuilderVersion,
		Full:           req.Full,
		Deltas:         req.Deltas,
	})
	if err != nil {
		return manifest.Manifest{}, err
	}
	if err := manifest.PublishVerifiedManifest(root, manifest.ManifestFileName(req.Generation), m); err != nil {
		return manifest.Manifest{}, err
	}
	return m, nil
}

// NewSnapshotManifest creates and validates a serving snapshot manifest (v6),
// embedding canonical Fields so readers can perform additive schema evolution.
func NewSnapshotManifest(req SnapshotManifestRequest) (manifest.Manifest, error) {
	formatVersion := req.FormatVersion
	if formatVersion == "" {
		formatVersion = manifest.FormatVersionSegmentV6
	}
	postingEncoding := req.PostingEncoding
	if postingEncoding == "" {
		postingEncoding = defaultPostingEncoding
	}
	codec, err := parser.NewSchemaCodec(req.Fields)
	if err != nil {
		return manifest.Manifest{}, err
	}
	canonicalFields := make(core.Schema, len(req.Fields))
	for _, fc := range codec.Fields() {
		canonicalFields[fc.Field] = fc.Option
	}
	m := manifest.Manifest{
		ManifestVersion: defaultManifestVersion,
		IndexName:       req.IndexName,
		Generation:      req.Generation,
		SchemaHash:      codec.SchemaHash(),
		Fields:          canonicalFields,
		FormatVersion:   formatVersion,
		PostingEncoding: postingEncoding,
		BuilderVersion:  req.BuilderVersion,
		CreatedAtUnix:   time.Now().Unix(),
		Full:            req.Full,
		Deltas:          req.Deltas,
	}
	if err := m.Validate(); err != nil {
		return manifest.Manifest{}, err
	}
	return m, nil
}

// --------------------------------------------------------------------------------
// Internal helpers
// --------------------------------------------------------------------------------

func buildStreamingSegmentsToDir(dir string, codec *parser.SchemaCodec, docs []*core.Document, opts BuildDirectoryOptions) ([]manifest.SegmentDescriptor, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	if err := validateUniqueDocIDs(docs); err != nil {
		return nil, err
	}
	maxDocsPerSegment := opts.MaxDocsPerSegment
	if maxDocsPerSegment <= 0 || maxDocsPerSegment > len(docs) {
		maxDocsPerSegment = len(docs)
	}

	normOpt := opts.normalizeOptions()
	segments := make([]manifest.SegmentDescriptor, 0, (len(docs)+maxDocsPerSegment-1)/maxDocsPerSegment)
	segIdx := 0
	for start := 0; start < len(docs); start += maxDocsPerSegment {
		end := start + maxDocsPerSegment
		if end > len(docs) {
			end = len(docs)
		}
		chunk := docs[start:end]
		seg, err := startStreamingSegment(dir, segIdx, codec, opts)
		if err != nil {
			return nil, err
		}
		for _, doc := range chunk {
			encoded, err := encodeDocument(codec, doc, normOpt)
			if err != nil {
				seg.abort()
				return nil, err
			}
			if err := commitEncodedDoc(seg.sb, encoded); err != nil {
				seg.abort()
				return nil, err
			}
			if err := seg.wildAcc.Add(encoded.wildcards); err != nil {
				seg.abort()
				return nil, err
			}
			if seg.docCount == 0 {
				seg.minDoc, seg.maxDoc = doc.ID, doc.ID
			} else {
				if doc.ID < seg.minDoc {
					seg.minDoc = doc.ID
				}
				if doc.ID > seg.maxDoc {
					seg.maxDoc = doc.ID
				}
			}
			seg.docCount++
		}
		desc, err := seg.finish(dir, segIdx)
		if err != nil {
			return nil, err
		}
		segments = append(segments, desc)
		segIdx++
	}
	return segments, nil
}

func generationDir(prefix string, generation uint64) string {
	return fmt.Sprintf("%s-%06d", prefix, generation)
}

func makeBuildTmpDir(root, prefix string, generation uint64) (string, *filelock.Lock, error) {
	tmpRoot := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return "", nil, err
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, fmt.Sprintf("%s-%06d-*", prefix, generation))
	if err != nil {
		return "", nil, err
	}
	lk, err := filelock.LockBlocking(filepath.Join(tmpDir, filelock.BuildLockFileName))
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", nil, err
	}
	return tmpDir, lk, nil
}

func ensureGenerationAbsent(finalDir string) error {
	if _, err := os.Stat(finalDir); err == nil {
		return fmt.Errorf("%w: %s", ErrGenerationExists, finalDir)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func publishBuiltDir(root, tmpDir, finalDir string, buildLock *filelock.Lock) error {
	pubLock, err := manifest.LockPublish(root)
	if err != nil {
		return err
	}
	defer pubLock.Unlock()

	_ = os.RemoveAll(filepath.Join(tmpDir, ".runs"))
	_ = os.RemoveAll(filepath.Join(tmpDir, ".wildcard-runs"))
	if buildLock != nil {
		_ = buildLock.Unlock()
	}
	_ = os.Remove(filepath.Join(tmpDir, filelock.BuildLockFileName))
	_ = manifest.SyncDirBestEffort(tmpDir)

	parent := filepath.Dir(finalDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(finalDir); err == nil {
		return fmt.Errorf("%w: %s", ErrGenerationExists, finalDir)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTEMPTY) {
			return fmt.Errorf("%w: %s", ErrGenerationExists, finalDir)
		}
		return err
	}
	_ = manifest.SyncDirBestEffort(parent)
	return nil
}
