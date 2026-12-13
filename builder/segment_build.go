package builder

import (
	"fmt"
	"io"
	"sort"

	"github.com/RoaringBitmap/roaring/roaring64"
	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

type postingSink interface {
	AddRecord(field string, record any, entries []core.EntryID) error
}

// BuildSegmentsFromDocsOptions controls memory usage by splitting build into multiple segments.
//
// Why this helps:
// - SegmentBuilder's in-memory configuration accumulates postings before Write().
// - Splitting docs into multiple segments caps peak memory to ~one segment worth of postings.
type BuildSegmentsFromDocsOptions struct {
	// MaxDocsPerSegment limits how many docs are built into one segment.
	// <= 0 means "no limit" (single segment).
	MaxDocsPerSegment int
	// IgnoreUnindexedFields tolerates documents that reference fields absent from
	// the schema. Default (false) fails the build.
	IgnoreUnindexedFields bool
	// PostingEncoding selects the default physical posting list encoding for
	// segments built by this call. Zero value (PostingEncodingRaw) preserves
	// explicit opt-in; PostingEncodingBlock128 compresses lists with count >= 128.
	PostingEncoding segment.PostingEncoding
	// FieldPostingEncodings optionally overrides PostingEncoding per field
	// without affecting core.Schema or SchemaHash.
	FieldPostingEncodings map[core.FieldName]segment.PostingEncoding
}

// BuildSegmentFromDocsOptions controls single-segment physical format options.
type BuildSegmentFromDocsOptions struct {
	// IgnoreUnindexedFields tolerates documents that reference fields absent from
	// the schema. Default (false) fails the build; see NormalizeOptions.
	IgnoreUnindexedFields bool
	// PostingEncoding selects the default physical posting list encoding.
	// Zero value (PostingEncodingRaw) preserves explicit opt-in;
	// PostingEncodingBlock128 compresses lists with count >= 128.
	PostingEncoding segment.PostingEncoding
	// FieldPostingEncodings optionally overrides PostingEncoding per field
	// without affecting core.Schema or SchemaHash.
	FieldPostingEncodings map[core.FieldName]segment.PostingEncoding
}

func (o BuildSegmentFromDocsOptions) normalizeOptions() NormalizeOptions {
	return NormalizeOptions{IgnoreUnindexedFields: o.IgnoreUnindexedFields}
}

// BuildSegmentsFromDocs exports docs into one or multiple mmap segments.
//
// It calls newWriter for each segment (segIdx starts from 0).
// Every Segment v6 embeds its own wildcard entries.
func BuildSegmentsFromDocs(
	newWriter func(segIdx int) (io.Writer, error),
	schema core.Schema,
	docs []*core.Document,
	opt BuildSegmentsFromDocsOptions,
) (int, error) {
	codec, err := parser.NewSchemaCodec(schema)
	if err != nil {
		return 0, err
	}
	if err := validatePostingEncodingOptions(codec, opt.PostingEncoding, opt.FieldPostingEncodings); err != nil {
		return 0, err
	}
	// Validate the complete corpus before creating any writer. This makes the
	// failure boundary identical for single- and multi-segment builds.
	if err := validateUniqueDocIDs(docs); err != nil {
		return 0, err
	}
	segOpts := BuildSegmentFromDocsOptions{
		IgnoreUnindexedFields: opt.IgnoreUnindexedFields,
		PostingEncoding:       opt.PostingEncoding,
		FieldPostingEncodings: opt.FieldPostingEncodings,
	}
	if opt.MaxDocsPerSegment <= 0 || opt.MaxDocsPerSegment >= len(docs) {
		w, err := newWriter(0)
		if err != nil {
			return 0, err
		}
		err = writeSegmentFromDocsWithCodec(w, codec, docs, segOpts)
		if err != nil {
			return 0, err
		}
		return 1, nil
	}
	segIdx := 0
	for start := 0; start < len(docs); start += opt.MaxDocsPerSegment {
		end := start + opt.MaxDocsPerSegment
		if end > len(docs) {
			end = len(docs)
		}
		chunk := docs[start:end]

		w, err := newWriter(segIdx)
		if err != nil {
			return segIdx, err
		}

		err = writeSegmentFromDocsWithCodec(w, codec, chunk, segOpts)
		if err != nil {
			return segIdx + 1, err
		}
		segIdx++
	}
	return segIdx, nil
}

func validateUniqueDocIDs(docs []*core.Document) error {
	seen := roaring64.New()
	for _, doc := range docs {
		if doc == nil {
			return fmt.Errorf("nil document")
		}
		key := docIDKey(doc.ID)
		if seen.Contains(key) {
			return fmt.Errorf("duplicate doc id %d in full build", doc.ID)
		}
		seen.Add(key)
	}
	return nil
}

// BuildSegmentFromDocs exports documents into a v6 segment. Z-Entries and block
// checksums are always embedded by the writer; opts carries physical encoding
// and normalization behavior.
func BuildSegmentFromDocs(w io.Writer, schema core.Schema, docs []*core.Document, opts BuildSegmentFromDocsOptions) error {
	codec, err := parser.NewSchemaCodec(schema)
	if err != nil {
		return err
	}
	return buildSegmentFromDocsWithCodec(w, codec, docs, opts)
}

func validatePostingEncodingOptions(codec *parser.SchemaCodec, def segment.PostingEncoding, overrides map[core.FieldName]segment.PostingEncoding) error {
	if !def.Valid() {
		return fmt.Errorf("invalid posting encoding %v", def)
	}
	for field, enc := range overrides {
		if !enc.Valid() {
			return fmt.Errorf("field %s: invalid posting encoding %v", field, enc)
		}
		if _, ok := codec.Field(field); !ok {
			return fmt.Errorf("FieldPostingEncodings references unknown schema field %q", field)
		}
	}
	return nil
}

func buildSegmentFromDocsWithCodec(w io.Writer, codec *parser.SchemaCodec, docs []*core.Document, opts BuildSegmentFromDocsOptions) error {
	if err := validatePostingEncodingOptions(codec, opts.PostingEncoding, opts.FieldPostingEncodings); err != nil {
		return err
	}
	if err := validateUniqueDocIDs(docs); err != nil {
		return err
	}
	return writeSegmentFromDocsWithCodec(w, codec, docs, opts)
}

// writeSegmentFromDocsWithCodec writes a corpus whose DocIDs were already
// validated as globally unique by the owning build operation.
func writeSegmentFromDocsWithCodec(w io.Writer, codec *parser.SchemaCodec, docs []*core.Document, opts BuildSegmentFromDocsOptions) error {
	if err := validateCodecContainers(codec); err != nil {
		return err
	}
	if err := validatePostingEncodingOptions(codec, opts.PostingEncoding, opts.FieldPostingEncodings); err != nil {
		return err
	}
	sw, err := segment.NewSegmentBuilder(w, segment.SegmentBuilderOptions{
		PostingEncoding:       opts.PostingEncoding,
		FieldPostingEncodings: opts.FieldPostingEncodings,
	})
	if err != nil {
		return err
	}
	defer sw.Close()
	sw.SetDocCount(len(docs))

	// Config fields from the compiled schema (single source of truth).
	for _, fc := range codec.Fields() {
		if err := sw.AddField(fc.Field, fc.Option); err != nil {
			return err
		}
	}

	wildcardEIDs, err := exportDocsToSegment(sw, codec, docs, opts.normalizeOptions())
	if err != nil {
		return err
	}

	sort.Slice(wildcardEIDs, func(i, j int) bool {
		return wildcardEIDs[i] < wildcardEIDs[j]
	})
	sw.SetWildcards(wildcardEIDs)

	return sw.Write()
}

func exportDocsToSegment(sw postingSink, codec *parser.SchemaCodec, docs []*core.Document, normOpt NormalizeOptions) (core.Entries, error) {
	var wildcardEIDs core.Entries

	// Iterate over all documents
	for _, doc := range docs {
		encoded, err := encodeDocument(codec, doc, normOpt)
		if err != nil {
			return nil, err
		}
		if err := commitEncodedDoc(sw, encoded); err != nil {
			return nil, err
		}
		wildcardEIDs = append(wildcardEIDs, encoded.wildcards...)
	}

	return wildcardEIDs, nil
}

// encodedDoc is a fully-encoded document held in a document-local buffer before
// being committed to the sink. Pre-encoding makes commit atomic (§4.1.4): a
// per-predicate encode failure aborts the whole document without ever touching
// the sink, so no half-document is written.
type encodedDoc struct {
	records   []encodedRecord
	wildcards core.Entries
}

type encodedRecord struct {
	field  string
	record any
	eid    core.EntryID
}

// encodeDocument validates+normalizes the document and encodes every predicate
// into a document-local buffer. All errors here are doc-level (isolatable): the
// sink is not touched, so the caller may skip the document under FailSkip
// without leaving partial state.
func encodeDocument(codec *parser.SchemaCodec, doc *core.Document, normOpt NormalizeOptions) (encodedDoc, error) {
	norm, err := ValidateAndNormalizeDocument(codec, doc, normOpt)
	if err != nil {
		return encodedDoc{}, err
	}

	var out encodedDoc
	for conjIdx, conj := range norm.Cons {
		// K is computed from the NORMALIZED conjunction so dropped unindexed
		// fields never inflate it (§4.1.2).
		incSize := conj.IncludeCount()
		if !core.ValidIdxOrSize(conjIdx) || !core.ValidIdxOrSize(incSize) {
			return encodedDoc{}, fmt.Errorf("doc %d conjunction %d invalid encoding size: K=%d", norm.ID, conjIdx, incSize)
		}
		conjID := core.NewConjID(norm.ID, conjIdx, incSize)

		if incSize == 0 {
			out.wildcards = append(out.wildcards, core.NewEntryID(conjID, true))
		}

		// Iterate over predicates. PredicateEncoder is the only layer that knows
		// how a field's logical Constraint maps to physical segment keys; the
		// exporter only assigns EntryIDs and buffers those encoded keys.
		encodedIncFields := 0
		for field, exprs := range conj.Constraints {
			fieldCodec, ok := codec.Field(field)
			if !ok {
				// Only reachable when IgnoreUnindexedFields is set; the field was
				// already dropped from a normalized copy, so this is defensive.
				continue
			}
			fieldHadInclude := false
			for _, expr := range exprs {
				eid := core.NewEntryID(conjID, expr.Incl)
				postings, err := fieldCodec.Encoder.EncodeConstraint(expr)
				if err != nil {
					return encodedDoc{}, fmt.Errorf("field %s encode predicate: %w", field, err)
				}
				if len(postings) == 0 {
					return encodedDoc{}, fmt.Errorf("doc %d conjunction %d field %q: %w", norm.ID, conjIdx, field, core.ErrEmptyConstraint)
				}
				if expr.Incl {
					fieldHadInclude = true
				}
				for _, posting := range postings {
					out.records = append(out.records, encodedRecord{field: string(field), record: posting.Record, eid: eid})
				}
			}
			if fieldHadInclude {
				encodedIncFields++
			}
		}
		if encodedIncFields != incSize {
			return encodedDoc{}, fmt.Errorf("doc %d conjunction %d include field count mismatch: encoded=%d K=%d", norm.ID, conjIdx, encodedIncFields, incSize)
		}
	}
	return out, nil
}

// commitEncodedDoc writes a fully-encoded document to the sink in one shot.
// A failure here is builder-level (e.g. spill IO), not isolatable: the document
// was already validated, so an error means the sink itself failed.
func commitEncodedDoc(sink postingSink, doc encodedDoc) error {
	for _, r := range doc.records {
		if err := sink.AddRecord(r.field, r.record, []core.EntryID{r.eid}); err != nil {
			return err
		}
	}
	return nil
}
