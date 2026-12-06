package segment

import (
	"fmt"
	"io"
	"sync"

	"github.com/echoface/be_indexer/core"
)

// BlockContext carries the posting block reference and per-query CursorSink so
// index readers can emit zero-copy, zero-allocation PostingIterators at query time.
type BlockContext struct {
	// PostingBlock contains the serialized postings referenced by this field's index.
	PostingBlock []byte `json:"Pl"`
	// Sink collects matched iterators for the current field lookup.
	Sink *CursorSink `json:"-"`
}

// EmitPostingRef appends a pooled FlatPostingCursor for ref into ctx.Sink.
func (ctx *BlockContext) EmitPostingRef(ref PostingRef) error {
	return ctx.Sink.AddPostingRef(ctx.PostingBlock, ref)
}

// EmitPostingAtOffset appends a pooled FlatPostingCursor starting at offset in PostingBlock.
func (ctx *BlockContext) EmitPostingAtOffset(offset uint64) error {
	return ctx.Sink.AddPostingAtOffset(ctx.PostingBlock, offset)
}

// EmitEntries appends a pooled FlatPostingCursor over a sorted EntryID slice.
func (ctx *BlockContext) EmitEntries(entries []core.EntryID) {
	ctx.Sink.AddEntries(entries)
}

// EmitIterator appends a custom PostingIterator into ctx.Sink.
func (ctx *BlockContext) EmitIterator(it core.PostingIterator) {
	ctx.Sink.AddIterator(it)
}

// IndexReader reads a serialized index block and provides query access.
// Instances are created during SegmentReader construction (cold path, once per
// block) and queried during retrieval (hot path). Implementations must be safe
// for concurrent MatchQuery calls and emit matched cursors into ctx.Sink.
type IndexReader interface {
	MatchQuery(ctx *BlockContext, field core.FieldName, query core.QueryKey) error
}

// IndexValidator validates references to a separate posting block after all
// field blocks have been loaded. Containers with cross-block references should
// implement this cold-path capability so malformed artifacts fail at open.
type IndexValidator interface {
	Validate(ctx BlockContext) error
}

// IndexBuilder is responsible for a field's entire indexing logic during
// segment construction. AddRecord is called for each (record, entries) pair in
// document insertion order. Build is called once per field after all records
// have been added; the index writes its blocks via the provided BlockWriter.
type IndexBuilder interface {
	AddRecord(record any, entries []core.EntryID) error
	Build(bw BlockWriter) error
}

// BlockWriter allows index builders to write named blocks into the segment.
type BlockWriter interface {
	WriteBlock(kind string, data []byte) error
}

// StreamBlockWriter is an optional extension of BlockWriter for builders that
// can emit a block incrementally instead of materializing it as one []byte.
type StreamBlockWriter interface {
	BlockWriter
	OpenBlock(kind string) (BlockStream, error)
}

// BlockStream is an in-progress block opened via StreamBlockWriter.OpenBlock.
type BlockStream interface {
	io.Writer
	Close() error
}

// BuilderEnv carries build-time configuration from the framework to index builders.
type BuilderEnv struct {
	// MaxBufferBytes is the approximate in-memory byte budget (keys + EntryIDs)
	// per field collector before spilling a sorted run to TmpDir.
	// <= 0 disables spill (in-memory only).
	MaxBufferBytes int64
	// TmpDir is the spill file directory when MaxBufferBytes > 0.
	TmpDir string
	// PostingEncoding selects the physical encoding for posting lists written
	// by this field's builder (zero value = PostingEncodingRaw).
	PostingEncoding PostingEncoding
}

// IndexReaderFactory creates an IndexReader from serialized block bytes.
type IndexReaderFactory func(blockBytes []byte) (IndexReader, error)

// IndexBuilderFactory creates an IndexBuilder with the given environment.
type IndexBuilderFactory func(env BuilderEnv) IndexBuilder

// IndexDef describes a registered index implementation.
type IndexDef struct {
	Reader  IndexReaderFactory
	Builder IndexBuilderFactory
}

var (
	registryMu sync.RWMutex
	registry   = map[string]IndexDef{}
)

// RegisterIndex installs a named index kind. kind is the value used in
// FieldOption.IndexType (e.g. "default", "ac_matcher", "ext_range").
// Safe for concurrent use; duplicate registrations panic.
func RegisterIndex(kind string, def IndexDef) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[kind]; dup {
		panic(fmt.Sprintf("RegisterIndex(%q): duplicate registration", kind))
	}
	registry[kind] = def
}

// NewIndexReader creates an IndexReader for the given kind.
func NewIndexReader(kind string, blockBytes []byte) (IndexReader, error) {
	registryMu.RLock()
	e, ok := registry[kind]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown index kind %q", kind)
	}
	if e.Reader == nil {
		return nil, fmt.Errorf("index kind %q has no reader", kind)
	}
	return e.Reader(blockBytes)
}

// NewIndexBuilder creates an IndexBuilder for the given kind and env.
func NewIndexBuilder(kind string, env BuilderEnv) (IndexBuilder, error) {
	registryMu.RLock()
	def, ok := registry[kind]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown index kind %q", kind)
	}
	if def.Builder == nil {
		return nil, fmt.Errorf("index kind %q has no builder", kind)
	}
	return def.Builder(env), nil
}

// HasIndex reports whether an index kind is registered.
func HasIndex(kind string) bool {
	registryMu.RLock()
	_, ok := registry[kind]
	registryMu.RUnlock()
	return ok
}

// ValidateFieldOptions verifies that every field's IndexType resolves to a
// registered index kind.
func ValidateFieldOptions(fields []core.SchemaField) error {
	for _, field := range fields {
		kind := field.Option.IndexType
		if !HasIndex(kind) {
			return fmt.Errorf("field %s: %w: %q", field.Field, core.ErrUnknownContainer, kind)
		}
	}
	return nil
}
