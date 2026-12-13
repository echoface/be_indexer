package segment

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/echoface/be_indexer/v2/core"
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
	// WildcardsWriter, when non-nil, streams a pre-sorted entries block in
	// encodeEntriesBlock format directly into the __wildcards block instead of
	// encoding Wildcards in memory.
	WildcardsWriter func(w io.Writer) error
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
	wildcardsWriter       func(w io.Writer) error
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
		wildcardsWriter:       opts.WildcardsWriter,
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
	b.wildcardsWriter = nil
}

func (b *SegmentBuilder) SetWildcardsWriter(fn func(w io.Writer) error) {
	b.wildcardsWriter = fn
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
		bw := newSegmentBlockWriter(field, b.w, &b.offset, blockIndex)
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

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	metaOffset := b.offset
	if err := b.writeBytes(metaBytes); err != nil {
		return err
	}
	var footer [8]byte
	binary.LittleEndian.PutUint64(footer[:], metaOffset)
	return b.writeBytes(footer[:])
}

func (b *SegmentBuilder) writeWildcardsBlock(blockIndex map[string]BlockDef) error {
	bw := newSegmentBlockWriter("", b.w, &b.offset, blockIndex)
	s, err := bw.openNamedBlock(wildcardsBlockName, "", BlockKindWildcards)
	if err != nil {
		return err
	}
	if b.wildcardsWriter != nil {
		if err := b.wildcardsWriter(s); err != nil {
			return err
		}
	} else {
		wildcards := append(core.Entries(nil), b.wildcards...)
		sort.Slice(wildcards, func(i, j int) bool { return wildcards[i] < wildcards[j] })
		if _, err := s.Write(encodeEntriesBlock(wildcards)); err != nil {
			return err
		}
	}
	return s.Close()
}

func (b *SegmentBuilder) writeBytes(data []byte) error {
	n, err := b.w.Write(data)
	b.offset += uint64(n)
	if err != nil {
		return err
	}
	if n != len(data) {
		return fmt.Errorf("short write: wrote %d of %d bytes", n, len(data))
	}
	return nil
}

func (b *SegmentBuilder) Close() error {
	if b == nil {
		return nil
	}
	b.closed = true
	b.builders = nil
	b.wildcards = nil
	b.wildcardsWriter = nil
	if b.tmpDir != "" {
		if err := os.RemoveAll(b.tmpDir); err != nil {
			return err
		}
		b.tmpDir = ""
	}
	return nil
}
