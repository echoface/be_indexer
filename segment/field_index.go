package segment

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/echoface/be_indexer/v2/core"
)

// ErrExplainUnsupported is returned by ExplainDocument when a schema uses an
// index kind that is registered without an IndexDef.Match explainer. Refusing
// to guess avoids silently reporting wrong equality results for non-equality
// custom containers (such as prefix, regex, or spatial indexes).
var ErrExplainUnsupported = errors.New("index container does not implement explain matcher")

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

// RecordMatcher evaluates whether a single build-side encoded record matches a
// single query-side QueryKey under an index container's semantics. It powers
// ExplainDocument and returns an optional human-readable match detail (e.g. the
// matched pattern, interval, or prefix).
type RecordMatcher func(record any, query core.QueryKey) (matched bool, detail string, err error)

// ExactTermMatcher is the reusable RecordMatcher for exact-term dictionary
// containers (default FlatDict, mph_dict, fst_dict, or custom exact dicts).
func ExactTermMatcher(record any, query core.QueryKey) (bool, string, error) {
	if query.Kind != core.QueryKeyString {
		return false, "", fmt.Errorf("exact term index: query must be string, got %T", query.Value())
	}
	var term string
	switch r := record.(type) {
	case string:
		term = r
	case []byte:
		term = string(r)
	default:
		return false, "", fmt.Errorf("exact term index: expected string or []byte record, got %T", record)
	}
	if term == query.Str {
		return true, fmt.Sprintf("matched term %q", term), nil
	}
	return false, "", nil
}

// IndexDef describes a registered index implementation.
type IndexDef struct {
	Reader  IndexReaderFactory
	Builder IndexBuilderFactory
	// Match defines pairwise (record, query) matching semantics for ExplainDocument.
	// Exact-term dictionaries can reuse ExactTermMatcher. Leaving Match nil causes
	// ExplainDocument to fail closed with ErrExplainUnsupported instead of silently
	// falling back to equality.
	Match RecordMatcher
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

// ValidateExplainable verifies that every field's IndexType is registered AND
// declares an IndexDef.Match explainer.
func ValidateExplainable(fields []core.SchemaField) error {
	registryMu.RLock()
	defer registryMu.RUnlock()
	for _, field := range fields {
		kind := field.Option.IndexType
		def, ok := registry[kind]
		if !ok {
			return fmt.Errorf("field %s: %w: %q", field.Field, core.ErrUnknownContainer, kind)
		}
		if def.Match == nil {
			return fmt.Errorf("field %s (index %q): %w", field.Field, kind, ErrExplainUnsupported)
		}
	}
	return nil
}

// MatchRecord invokes the registered RecordMatcher for kind.
func MatchRecord(kind string, record any, query core.QueryKey) (bool, string, error) {
	registryMu.RLock()
	def, ok := registry[kind]
	registryMu.RUnlock()
	if !ok {
		return false, "", fmt.Errorf("%w: %q", core.ErrUnknownContainer, kind)
	}
	if def.Match == nil {
		return false, "", fmt.Errorf("index %q: %w", kind, ErrExplainUnsupported)
	}
	return def.Match(record, query)
}
