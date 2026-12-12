package segment

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/echoface/be_indexer/core"
)

// DefaultMaxSpillBufferBytes is the default per-field byte budget (64 MiB) used
// by streaming builders before spilling sorted runs to disk.
const DefaultMaxSpillBufferBytes int64 = 64 << 20

var ErrBuilderClosed = errors.New("segment builder is closed")

// SegmentBuilderOptions configures a SegmentBuilder. The zero value builds the
// entire segment in memory with no spill and no wildcards.
type SegmentBuilderOptions struct {
	// MaxBufferBytes is the approximate per-field in-memory byte budget
	// (keys + EntryIDs) at which a field collector spills a sorted run to TmpDir.
	// <= 0 disables spill entirely (in-memory only). When > 0, TmpDir must be non-empty.
	MaxBufferBytes int64
	// TmpDir is the parent directory for spill runs. The builder creates and
	// owns a private child directory; the parent and its other files are never
	// removed. Ignored when MaxBufferBytes <= 0.
	TmpDir string
	// Wildcards are the K=0 entries encoded into the __wildcards block.
	Wildcards core.Entries
	// WildcardsBlockFile, when non-empty, is a pre-sorted sidecar in
	// encodeEntriesBlock format streamed into the __wildcards block instead of Wildcards.
	WildcardsBlockFile string
	// PostingEncoding selects the default physical posting list encoding for all
	// fields in this segment. Zero value (PostingEncodingRaw) preserves explicit
	// opt-in; PostingEncodingBlock128 compresses lists with count >= 128.
	PostingEncoding PostingEncoding
	// FieldPostingEncodings optionally overrides PostingEncoding for individual
	// fields without affecting core.Schema or SchemaHash.
	FieldPostingEncodings map[core.FieldName]PostingEncoding
}

// SegmentBuilder builds a complete memory-mappable Segment v6 file.
type SegmentBuilder struct {
	docCount int
	fields   map[string]FieldMetadata
	builders map[string]IndexBuilder

	w      io.Writer
	offset uint64

	maxBytes              int64
	tmpDir                string
	postingEncoding       PostingEncoding
	fieldPostingEncodings map[core.FieldName]PostingEncoding
	closed                bool
	wildcards             core.Entries
	wildcardsBlockFile    string

	blockChecksums map[string]string
	curChecksum    hash.Hash
}

// NewSegmentBuilder creates a single-use segment builder.
func NewSegmentBuilder(w io.Writer, opts SegmentBuilderOptions) (*SegmentBuilder, error) {
	if !opts.PostingEncoding.Valid() {
		return nil, fmt.Errorf("segment builder: invalid posting encoding %v", opts.PostingEncoding)
	}
	var fieldEncs map[core.FieldName]PostingEncoding
	if len(opts.FieldPostingEncodings) > 0 {
		fieldEncs = make(map[core.FieldName]PostingEncoding, len(opts.FieldPostingEncodings))
		for field, enc := range opts.FieldPostingEncodings {
			if !enc.Valid() {
				return nil, fmt.Errorf("segment builder: field %s has invalid posting encoding %v", field, enc)
			}
			fieldEncs[field] = enc
		}
	}
	if opts.MaxBufferBytes > 0 && opts.TmpDir == "" {
		return nil, fmt.Errorf("segment builder: TmpDir is required when MaxBufferBytes > 0")
	}
	var runDir string
	if opts.MaxBufferBytes > 0 {
		if err := os.MkdirAll(opts.TmpDir, 0o755); err != nil {
			return nil, fmt.Errorf("segment spill parent: %w", err)
		}
		var err error
		runDir, err = os.MkdirTemp(opts.TmpDir, "be-indexer-runs-*")
		if err != nil {
			return nil, fmt.Errorf("segment spill directory: %w", err)
		}
	}
	return &SegmentBuilder{
		fields:                make(map[string]FieldMetadata),
		builders:              make(map[string]IndexBuilder),
		w:                     w,
		maxBytes:              opts.MaxBufferBytes,
		tmpDir:                runDir,
		postingEncoding:       opts.PostingEncoding,
		fieldPostingEncodings: fieldEncs,
		wildcards:             append(core.Entries(nil), opts.Wildcards...),
		wildcardsBlockFile:    opts.WildcardsBlockFile,
		blockChecksums:        make(map[string]string),
	}, nil
}

// NewInMemorySegmentBuilder creates the zero-spill convenience builder.
func NewInMemorySegmentBuilder(w io.Writer) *SegmentBuilder {
	b, _ := NewSegmentBuilder(w, SegmentBuilderOptions{})
	return b
}

func (b *SegmentBuilder) SetDocCount(count int) {
	b.docCount = count
}

func (b *SegmentBuilder) SetWildcards(entries core.Entries) {
	b.wildcards = append(b.wildcards[:0], entries...)
	b.wildcardsBlockFile = ""
}

func (b *SegmentBuilder) SetWildcardsBlockFile(path string) {
	b.wildcardsBlockFile = path
	b.wildcards = nil
}

func (b *SegmentBuilder) AddField(field core.FieldName, option core.FieldOption) error {
	if b.closed {
		return ErrBuilderClosed
	}
	normalized, err := core.NormalizeFieldOption(field, option)
	if err != nil {
		return err
	}
	name := string(field)
	if _, exists := b.fields[name]; exists {
		return fmt.Errorf("field %s already added", name)
	}
	indexName := normalized.IndexType
	enc := b.postingEncoding
	if override, ok := b.fieldPostingEncodings[field]; ok {
		enc = override
	}
	env := BuilderEnv{
		MaxBufferBytes:  b.maxBytes,
		TmpDir:          b.tmpDir,
		PostingEncoding: enc,
	}
	cb, err := NewIndexBuilder(indexName, env)
	if err != nil {
		return fmt.Errorf("field %s: %w", name, err)
	}
	b.fields[name] = FieldMetadata{Name: name, IndexType: normalized.IndexType, Encoder: normalized.Encoder}
	b.builders[name] = cb
	return nil
}

func (b *SegmentBuilder) AddRecord(field string, record any, entries []core.EntryID) error {
	if b.closed {
		return ErrBuilderClosed
	}
	cb, ok := b.builders[field]
	if !ok {
		return fmt.Errorf("field %s not found", field)
	}
	return cb.AddRecord(record, entries)
}

func (b *SegmentBuilder) Write() (err error) {
	if b.closed {
		return ErrBuilderClosed
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	if err := b.writeBytes(MagicNumber); err != nil {
		return err
	}

	blockIndex := make(map[string]BlockDef)

	fields := make([]string, 0, len(b.fields))
	for f := range b.fields {
		fields = append(fields, f)
	}
	sort.Strings(fields)

	for _, field := range fields {
		cb := b.builders[field]
		bw := newSegmentBlockWriter(field, b.w, &b.offset, blockIndex, b.blockChecksums)
		if err := cb.Build(bw); err != nil {
			return fmt.Errorf("field %s build failed: %w", field, err)
		}
	}

	if err := b.writeWildcardsBlock(blockIndex); err != nil {
		return err
	}

	meta := MetaBlock{
		Version:        SegmentVersionV6,
		DocCount:       b.docCount,
		BlockIndex:     blockIndex,
		WildcardsBlock: wildcardsBlockName,
	}
	for _, field := range fields {
		meta.Fields = append(meta.Fields, b.fields[field])
	}
	schemaHash, err := schemaHashFromFieldDumps(meta.Fields)
	if err != nil {
		return err
	}
	meta.SchemaHash = schemaHash

	for name, sum := range b.blockChecksums {
		if def, ok := blockIndex[name]; ok {
			def.Checksum = sum
			blockIndex[name] = def
		}
	}

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	metaOffset := b.offset
	if err := b.writeBytes(metaBytes); err != nil {
		return err
	}
	footer := make([]byte, 8)
	binary.LittleEndian.PutUint64(footer, metaOffset)
	return b.writeBytes(footer)
}

func (b *SegmentBuilder) writeWildcardsBlock(blockIndex map[string]BlockDef) error {
	if err := b.alignTo8(); err != nil {
		return err
	}
	wcOff := b.offset
	b.beginBlock()
	if b.wildcardsBlockFile != "" {
		if err := b.copyFromFile(b.wildcardsBlockFile); err != nil {
			return err
		}
	} else {
		wildcards := append(core.Entries(nil), b.wildcards...)
		sort.Slice(wildcards, func(i, j int) bool { return wildcards[i] < wildcards[j] })
		if err := b.writeBytes(encodeEntriesBlock(wildcards)); err != nil {
			return err
		}
	}
	wcSum := b.finishBlock()
	if _, exists := blockIndex[wildcardsBlockName]; exists {
		return fmt.Errorf("duplicate wildcards block %q", wildcardsBlockName)
	}
	blockIndex[wildcardsBlockName] = BlockDef{
		Kind:     BlockKindWildcards,
		Offset:   wcOff,
		Size:     b.offset - wcOff,
		Checksum: wcSum,
	}
	return nil
}

func (b *SegmentBuilder) copyFromFile(path string) error {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 64*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if werr := b.writeBytes(buf[:n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (b *SegmentBuilder) writeBytes(data []byte) error {
	n, err := b.w.Write(data)
	b.offset += uint64(n)
	if b.curChecksum != nil && n > 0 {
		b.curChecksum.Write(data[:n])
	}
	if err != nil {
		return err
	}
	if n != len(data) {
		return fmt.Errorf("short write: wrote %d of %d bytes", n, len(data))
	}
	return nil
}

func (b *SegmentBuilder) alignTo8() error {
	pad := (8 - int(b.offset%8)) % 8
	if pad == 0 {
		return nil
	}
	var zero [8]byte
	return b.writeBytes(zero[:pad])
}

func (b *SegmentBuilder) beginBlock() {
	b.curChecksum = sha256.New()
}

func (b *SegmentBuilder) finishBlock() string {
	if b.curChecksum == nil {
		return ""
	}
	sum := checksumPrefix + hex.EncodeToString(b.curChecksum.Sum(nil))
	b.curChecksum = nil
	b.blockChecksums[wildcardsBlockName] = sum
	return sum
}

func (b *SegmentBuilder) Close() error {
	if b == nil {
		return nil
	}
	b.closed = true
	b.builders = nil
	b.wildcards = nil
	if b.tmpDir != "" {
		if err := os.RemoveAll(b.tmpDir); err != nil {
			return err
		}
		b.tmpDir = ""
	}
	return nil
}
