package segment

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"

	mmapgo "github.com/blevesearch/mmap-go"

	"github.com/echoface/be_indexer/v2/core"
)

// ErrReaderClosed is returned when querying a SegmentReader or ResolvedField after Close().
var ErrReaderClosed = errors.New("segment reader is closed")

// blockLookup holds pre-resolved references for a field (all K values merged).
type blockLookup struct {
	pl      []byte
	readers map[string]IndexReader
}

// ResolvedField is an immutable, pre-resolved view of one field in a segment.
type ResolvedField struct {
	owner *SegmentReader
	name  core.FieldName
	block *blockLookup
}

// MatchQueryInto dispatches a physical query to this field's registered index
// using the caller-owned BlockContext (zero per-lookup heap allocation).
func (f *ResolvedField) MatchQueryInto(ctx *BlockContext, kind string, query core.QueryKey) error {
	if f == nil || f.block == nil {
		return nil
	}
	if f.owner != nil && f.owner.closed.Load() {
		return ErrReaderClosed
	}
	if f.block.readers == nil {
		return nil
	}
	reader, ok := f.block.readers[kind]
	if !ok {
		return nil
	}
	ctx.PostingBlock = f.block.pl
	return reader.MatchQuery(ctx, f.name, query)
}

// MatchQuery is a convenience wrapper around MatchQueryInto returning a slice of iterators.
func (f *ResolvedField) MatchQuery(kind string, query core.QueryKey) ([]core.PostingIterator, error) {
	var sink CursorSink
	ctx := BlockContext{Sink: &sink}
	if err := f.MatchQueryInto(&ctx, kind, query); err != nil {
		return nil, err
	}
	return sink.Iters, nil
}

type BlockChecksumMode int

const (
	BlockChecksumOnOpen BlockChecksumMode = iota
	BlockChecksumDisabled
)

type ReaderOptions struct {
	BlockChecksumMode BlockChecksumMode
}

type OpenFileOptions struct {
	ReaderOptions
	ExpectedSize     uint64
	ExpectedChecksum string
	VerifyFile       bool
}

// SegmentReader serves queries from an immutable Segment v6 byte slice.
type SegmentReader struct {
	b         []byte
	meta      *MetaBlock
	schema    core.Schema
	fields    map[core.FieldName]*ResolvedField
	wildcards core.Entries

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
	closer    func() error
}

func NewSegmentReader(b []byte) (*SegmentReader, error) {
	return NewSegmentReaderWithOptions(b, ReaderOptions{BlockChecksumMode: BlockChecksumOnOpen})
}

func NewSegmentReaderWithOptions(b []byte, opts ReaderOptions) (*SegmentReader, error) {
	if opts.BlockChecksumMode != BlockChecksumOnOpen && opts.BlockChecksumMode != BlockChecksumDisabled {
		return nil, fmt.Errorf("invalid block checksum mode %d", opts.BlockChecksumMode)
	}
	if len(b) < 16 {
		return nil, fmt.Errorf("truncated segment file")
	}

	magic := b[:8]
	if string(magic) != string(MagicNumber) {
		return nil, fmt.Errorf("invalid magic number")
	}

	metaOffset := binary.LittleEndian.Uint64(b[len(b)-8:])
	if metaOffset < uint64(len(MagicNumber)) || metaOffset > uint64(len(b)-8) {
		return nil, fmt.Errorf("invalid metadata offset %d", metaOffset)
	}

	metaBytes := b[metaOffset : len(b)-8]
	var meta MetaBlock
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
	}
	if meta.Version != SegmentVersionV6 {
		return nil, fmt.Errorf("unsupported segment version %d (expected v%d)", meta.Version, SegmentVersionV6)
	}
	fields := make(map[core.FieldName]*ResolvedField, len(meta.Fields))
	var wildcards core.Entries
	for name, def := range meta.BlockIndex {
		if _, err := checkedBlockBytes(b, metaOffset, def); err != nil {
			return nil, fmt.Errorf("invalid block %s: %w", name, err)
		}
	}
	if opts.BlockChecksumMode == BlockChecksumOnOpen {
		if err := verifyBlockChecksums(b, metaOffset, meta.BlockIndex); err != nil {
			return nil, err
		}
	} else if err := verifyBlockChecksumMetadata(meta.BlockIndex); err != nil {
		return nil, err
	}
	segSchema, err := schemaFromFieldDumps(meta.Fields)
	if err != nil {
		return nil, fmt.Errorf("invalid segment schema: %w", err)
	}
	expectedSchemaHash, err := core.ComputeSchemaHash(segSchema)
	if err != nil {
		return nil, fmt.Errorf("invalid segment schema: %w", err)
	}
	if meta.SchemaHash != expectedSchemaHash {
		return nil, fmt.Errorf("segment schema hash mismatch: got %s, computed %s", meta.SchemaHash, expectedSchemaHash)
	}
	if meta.WildcardsBlock == "" {
		return nil, fmt.Errorf("wildcards block is required")
	}
	blockDef, ok := meta.BlockIndex[meta.WildcardsBlock]
	if !ok {
		return nil, fmt.Errorf("wildcards block %q not found", meta.WildcardsBlock)
	}
	blockBytes, err := checkedBlockBytes(b, metaOffset, blockDef)
	if err != nil {
		return nil, fmt.Errorf("invalid block %s: %w", meta.WildcardsBlock, err)
	}
	wildcards, err = decodeEntriesBlock(blockBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse wildcards block: %w", err)
	}
	if blockDef.Kind != BlockKindWildcards || blockDef.Field != "" {
		return nil, fmt.Errorf("invalid wildcards block identity")
	}

	for _, fieldMeta := range meta.Fields {
		name := core.FieldName(fieldMeta.Name)
		if name == "" {
			return nil, fmt.Errorf("segment declares an empty field name")
		}
		if _, exists := fields[name]; exists {
			return nil, fmt.Errorf("segment declares duplicate field %q", name)
		}
		fields[name] = &ResolvedField{name: name, block: &blockLookup{}}
	}

	for name, def := range meta.BlockIndex {
		if def.Kind == BlockKindWildcards {
			if name != meta.WildcardsBlock {
				return nil, fmt.Errorf("duplicate wildcards block %q", name)
			}
			if def.Field != "" {
				return nil, fmt.Errorf("invalid wildcards block identity")
			}
			continue
		}
		if def.Field == "" || def.Kind == "" {
			return nil, fmt.Errorf("block %s is missing field or kind identity", name)
		}
		wantKey := blockKey(def.Field, def.Kind)
		if name != wantKey {
			return nil, fmt.Errorf("block key %q mismatches field/kind identity %q", name, wantKey)
		}
		resolved, ok := fields[core.FieldName(def.Field)]
		if !ok {
			return nil, fmt.Errorf("block %s references unknown field %q", name, def.Field)
		}
		fieldOpt := segSchema[core.FieldName(def.Field)]
		blk := resolved.block

		blockBytes, err := checkedBlockBytes(b, metaOffset, def)
		if err != nil {
			return nil, fmt.Errorf("invalid block %s: %w", name, err)
		}
		if def.Kind == BlockKindPostings {
			if blk.pl != nil {
				return nil, fmt.Errorf("field %s has duplicate %s block", def.Field, def.Kind)
			}
			blk.pl = blockBytes
			continue
		}
		// Unify BlockKindDict -> core.IndexNameDefault so all containers go through registry.
		indexKind := def.Kind
		if indexKind == BlockKindDict {
			indexKind = core.IndexNameDefault
		}
		if indexKind != fieldOpt.IndexType {
			return nil, fmt.Errorf("block %s has index kind %q, expected %q for field %q", name, indexKind, fieldOpt.IndexType, def.Field)
		}
		cr, err := NewIndexReader(indexKind, blockBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to load container %q for %s: %w", def.Kind, name, err)
		}
		if blk.readers == nil {
			blk.readers = make(map[string]IndexReader)
		}
		if _, exists := blk.readers[indexKind]; exists {
			return nil, fmt.Errorf("field %s has duplicate %s block", def.Field, def.Kind)
		}
		blk.readers[indexKind] = cr
	}

	reader := &SegmentReader{
		b:         b,
		meta:      &meta,
		schema:    segSchema,
		fields:    fields,
		wildcards: wildcards,
	}

	for _, field := range fields {
		field.owner = reader
		blk := field.block
		expectedKind := segSchema[field.name].IndexType
		if blk.pl != nil && blk.readers[expectedKind] == nil {
			return nil, fmt.Errorf("field %s has postings block without %s index", field.name, expectedKind)
		}
		for kind, cr := range blk.readers {
			if validator, ok := cr.(IndexValidator); ok {
				if err := validator.Validate(BlockContext{PostingBlock: blk.pl}); err != nil {
					return nil, fmt.Errorf("field %s index %s: %w", field.name, kind, err)
				}
			}
		}
	}

	return reader, nil
}

func OpenSegmentFile(path string, opts OpenFileOptions) (*SegmentReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if opts.ExpectedSize != 0 && uint64(info.Size()) != opts.ExpectedSize {
		return nil, fmt.Errorf("%s: size mismatch: got %d, want %d", path, info.Size(), opts.ExpectedSize)
	}
	if opts.VerifyFile {
		if opts.ExpectedChecksum == "" {
			return nil, fmt.Errorf("%s: expected checksum is required", path)
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return nil, err
		}
		got := checksumPrefix + hex.EncodeToString(h.Sum(nil))
		if got != opts.ExpectedChecksum {
			return nil, fmt.Errorf("%s: checksum mismatch", path)
		}
	}

	data, err := mmapgo.Map(f, mmapgo.RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("mmap %s: %w", path, err)
	}

	reader, err := NewSegmentReaderWithOptions(data, opts.ReaderOptions)
	if err != nil {
		_ = data.Unmap()
		return nil, err
	}
	reader.closer = data.Unmap
	return reader, nil
}

func verifyBlockChecksumMetadata(blocks map[string]BlockDef) error {
	if len(blocks) == 0 {
		return fmt.Errorf("segment requires at least one block")
	}
	for name, def := range blocks {
		if len(def.Checksum) != len(checksumPrefix)+sha256.Size*2 || def.Checksum[:len(checksumPrefix)] != checksumPrefix {
			return fmt.Errorf("block %s checksum must use sha256 format", name)
		}
		decoded, err := hex.DecodeString(def.Checksum[len(checksumPrefix):])
		if err != nil || len(decoded) != sha256.Size {
			return fmt.Errorf("block %s checksum must use sha256 format", name)
		}
	}
	return nil
}

func verifyBlockChecksums(b []byte, metaOffset uint64, blocks map[string]BlockDef) error {
	if err := verifyBlockChecksumMetadata(blocks); err != nil {
		return err
	}
	for name, def := range blocks {
		blockBytes, err := checkedBlockBytes(b, metaOffset, def)
		if err != nil {
			return fmt.Errorf("invalid block %s: %w", name, err)
		}
		sum := sha256.Sum256(blockBytes)
		got := checksumPrefix + hex.EncodeToString(sum[:])
		if def.Checksum != got {
			return fmt.Errorf("block %s checksum mismatch", name)
		}
	}
	return nil
}

func checkedBlockBytes(b []byte, metaOffset uint64, blockDef BlockDef) ([]byte, error) {
	if blockDef.Size == 0 {
		return nil, fmt.Errorf("empty block")
	}
	if blockDef.Offset > metaOffset {
		return nil, fmt.Errorf("offset %d exceeds metadata offset %d", blockDef.Offset, metaOffset)
	}
	if blockDef.Size > metaOffset-blockDef.Offset {
		return nil, fmt.Errorf("offset %d size %d exceeds data region %d", blockDef.Offset, blockDef.Size, metaOffset)
	}
	return b[blockDef.Offset : blockDef.Offset+blockDef.Size], nil
}

// Schema returns a copy of the canonical schema recorded in the segment footer.
func (sr *SegmentReader) Schema() core.Schema {
	if sr == nil || sr.schema == nil {
		return nil
	}
	out := make(core.Schema, len(sr.schema))
	for k, v := range sr.schema {
		out[k] = v
	}
	return out
}

func (sr *SegmentReader) ResolveField(field core.FieldName) (*ResolvedField, bool) {
	if sr == nil || sr.closed.Load() {
		return nil, false
	}
	resolved, ok := sr.fields[field]
	return resolved, ok
}

func (sr *SegmentReader) SchemaHash() string {
	if sr == nil || sr.meta == nil {
		return ""
	}
	return sr.meta.SchemaHash
}

func (sr *SegmentReader) Version() int {
	if sr == nil || sr.meta == nil {
		return 0
	}
	return sr.meta.Version
}

func (sr *SegmentReader) Wildcards() core.Entries {
	if sr == nil || sr.closed.Load() || len(sr.wildcards) == 0 {
		return nil
	}
	return sr.wildcards
}

// Close releases the backing storage (munmap for file-backed readers).
// Safe for concurrent and repeated calls via sync.Once.
func (sr *SegmentReader) Close() error {
	if sr == nil {
		return nil
	}
	sr.closeOnce.Do(func() {
		sr.closed.Store(true)
		if sr.closer != nil {
			closer := sr.closer
			sr.closer = nil
			sr.closeErr = closer()
		}
	})
	return sr.closeErr
}
