// Package custom_container is a minimal, end-to-end template showing how
// library users plug a custom index container + predicate encoder into
// be_indexer WITHOUT touching engine/segment/builder code:
//
//  1. Implement parser.PredicateEncoder: translate business predicates into
//     EncodedRecord (build) and EncodedQuery (query).
//  2. Implement segment.IndexBuilder/IndexReader: serialize the
//     per-field term→PostingRef table into a byte block and answer queries
//     against it with zero-copy posting cursors.
//  3. Register both in init() under the same name (along with Match for
//     ExplainDocument); users select it via FieldOption{IndexType: IndexName}.
//
// Data flow:
//
//	Build:  BuildSegment → EncodeConstraint → sink.AddRecord(field, record, entries)
//	        → segment writer → IndexBuilder.AddRecord(record, entries) → block bytes
//	Query:  EncodeAssignment → engine initCursors
//	        → ResolvedField.MatchQuery(Value)
//	        → IndexReader.MatchQuery → PostingIterators → K-Groups merge
//
// The demo semantic: stored terms are path prefixes; a query string matches
// every stored term that prefixes it (e.g. stored "/api" matches query
// "/api/v1/users"). Copy this package as a starting point for real
// containers (interval trees, tries, bloom-gated dictionaries, ...).
package custom_container

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

// IndexName selects this index/encoder pair in FieldOption.IndexType.
const IndexName = "example_prefix"

func distinctStrings(vs []string) []string {
	if len(vs) <= 1 {
		if len(vs) == 1 {
			return vs[:1:1]
		}
		return vs
	}
	if len(vs) == 2 {
		if vs[0] == vs[1] {
			return vs[:1:1]
		}
		return vs[:2:2]
	}
	seen := make(map[string]struct{}, len(vs))
	res := make([]string, 0, len(vs))
	for _, v := range vs {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		res = append(res, v)
	}
	return res
}

// --- encoder (build/query translation boundary) ---

// Encoder implements parser.PredicateEncoder. Build-side values are prefix
// strings; query-side values are full strings tested against those prefixes.
type Encoder struct{}

var _ parser.PredicateEncoder = Encoder{}

// EncodeConstraint emits one record per distinct prefix pattern. The segment writer
// hands every (term, PostingRef) of the field to our IndexBuilder.
func (Encoder) EncodeConstraint(expr *core.Constraint) ([]parser.EncodedRecord, error) {
	if expr == nil {
		return nil, fmt.Errorf("example: nil value expression")
	}
	if expr.Operator != core.ValueOpEQ {
		return nil, fmt.Errorf("%w: example encoder only supports EQ, got %d", core.ErrUnsupportedPredicate, expr.Operator)
	}
	patterns, err := parser.ValuesToStrings(expr.Value)
	if err != nil {
		return nil, err
	}
	patterns = distinctStrings(patterns)
	sort.Strings(patterns)
	out := make([]parser.EncodedRecord, 0, len(patterns))
	for _, p := range patterns {
		if p == "" {
			return nil, fmt.Errorf("%w: example: empty prefix pattern", core.ErrEmptyConstraint)
		}
		if len(p) > 255 {
			return nil, fmt.Errorf("example: pattern longer than 255 bytes")
		}
		out = append(out, parser.EncodedRecord{Record: p})
	}
	return out, nil
}

// EncodeAssignment emits one container lookup per assignment string. The engine routes
// via the field's schema IndexType, so the encoder only produces values.
func (Encoder) EncodeAssignment(value interface{}) ([]parser.EncodedQuery, error) {
	texts, err := parser.ValuesToStrings(value)
	if err != nil {
		return nil, err
	}
	out := make([]parser.EncodedQuery, 0, len(texts))
	for _, s := range texts {
		out = append(out, core.StringQueryKey(s))
	}
	return out, nil
}

// --- build side (segment serialization) ---

// PrefixBuilder accumulates entries via AddRecord (full pipeline) or AddPosting (direct PostingRef).
type PrefixBuilder struct {
	merger *segment.SortedPostingMerger
	terms  []termRef // direct PostingRef references (test/advanced path)
}

type termRef struct {
	term string
	ref  segment.PostingRef
}

func NewPrefixBuilder(env segment.BuilderEnv) *PrefixBuilder {
	return &PrefixBuilder{
		merger: segment.NewSortedPostingMergerFromEnv(env),
	}
}

func (b *PrefixBuilder) AddRecord(record any, entries []core.EntryID) error {
	term, ok := record.(string)
	if !ok {
		termBytes, ok2 := record.([]byte)
		if !ok2 {
			return fmt.Errorf("PrefixBuilder: expected string or []byte record, got %T", record)
		}
		return b.merger.Add(termBytes, entries)
	}
	return b.merger.Add([]byte(term), entries)
}

func (b *PrefixBuilder) AddPosting(term string, ref segment.PostingRef) {
	b.terms = append(b.terms, termRef{term: term, ref: ref})
}

func (b *PrefixBuilder) Build(bw segment.BlockWriter) error {
	if b.merger != nil {
		_, err := b.merger.WritePostings(bw, func(key []byte, ref segment.PostingRef) error {
			b.terms = append(b.terms, termRef{term: string(key), ref: ref})
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(b.terms) == 0 {
		return nil
	}
	sort.Slice(b.terms, func(i, j int) bool { return b.terms[i].term < b.terms[j].term })
	size := 4
	for _, t := range b.terms {
		if len(t.term) > 255 {
			return fmt.Errorf("example: term %q longer than 255 bytes", t.term)
		}
		size += 1 + len(t.term) + 8 + 4
	}
	buf := make([]byte, 0, size)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(b.terms)))
	for _, t := range b.terms {
		buf = append(buf, uint8(len(t.term)))
		buf = append(buf, t.term...)
		buf = binary.LittleEndian.AppendUint64(buf, t.ref.Offset)
		buf = binary.LittleEndian.AppendUint32(buf, t.ref.Count)
	}
	return bw.WriteBlock(IndexName, buf)
}

// --- query side (zero-copy reader) ---

// PrefixIndex answers prefix queries over the serialized block. Created once at
// SegmentReader construction; MatchQuery must be safe for concurrent use
// (read-only state).
type PrefixIndex struct {
	entries []termRef
}

var (
	_ segment.IndexReader           = (*PrefixIndex)(nil)
	_ segment.IndexValidator        = (*PrefixIndex)(nil)
	_ parser.ExplainDetailFormatter = Encoder{}
)

// Validate verifies every PostingRef stored in the serialized prefix index block
// against ctx.PostingBlock when opening a segment.
func (r *PrefixIndex) Validate(ctx segment.BlockContext) error {
	for _, e := range r.entries {
		if err := segment.ValidatePostingRef(ctx.PostingBlock, e.ref); err != nil {
			return fmt.Errorf("example: prefix %q ref: %w", e.term, err)
		}
	}
	return nil
}

// NewPrefixReader decodes the block produced by PrefixBuilder.Build.
func NewPrefixReader(b []byte) (segment.IndexReader, error) {
	if len(b) < 4 {
		return nil, fmt.Errorf("example: truncated header")
	}
	count := binary.LittleEndian.Uint32(b[0:4])
	// Each entry encodes at least 1(len) + 0(term) + 8(offset) + 4(count) = 13 bytes.
	if uint64(count)*13 > uint64(len(b)-4) {
		return nil, fmt.Errorf("example: invalid entry count %d for block size %d", count, len(b))
	}
	r := &PrefixIndex{entries: make([]termRef, 0, count)}
	off := 4
	for i := uint32(0); i < count; i++ {
		if off+1 > len(b) {
			return nil, fmt.Errorf("example: truncated term length at entry %d", i)
		}
		tl := int(b[off])
		off++
		if off+tl+12 > len(b) {
			return nil, fmt.Errorf("example: truncated entry %d", i)
		}
		term := string(b[off : off+tl])
		off += tl
		ref := segment.PostingRef{
			Offset: binary.LittleEndian.Uint64(b[off:]),
			Count:  binary.LittleEndian.Uint32(b[off+8:]),
		}
		off += 12
		r.entries = append(r.entries, termRef{term: term, ref: ref})
	}
	if off != len(b) {
		return nil, fmt.Errorf("example: trailing bytes (%d of %d)", off, len(b))
	}
	return r, nil
}

// MatchQuery returns posting cursors for every stored prefix that prefixes the
// query string. Linear scan keeps the template simple; production containers
// should exploit their layout (binary search, trie, interval tree...).
func (r *PrefixIndex) MatchQuery(ctx *segment.BlockContext, _ core.FieldName, query core.QueryKey) error {
	if query.Kind != core.QueryKeyString {
		return fmt.Errorf("example: query must be string, got %T", query.Value())
	}
	q := query.Str
	for _, e := range r.entries {
		if !strings.HasPrefix(q, e.term) {
			continue
		}
		if err := ctx.EmitPostingRef(e.ref); err != nil {
			return fmt.Errorf("example: term %q posting: %w", e.term, err)
		}
	}
	return nil
}

func prefixRecordMatcher(record any, query core.QueryKey) (bool, string, error) {
	if query.Kind != core.QueryKeyString {
		return false, "", fmt.Errorf("example: query must be string, got %T", query.Value())
	}
	var prefix string
	switch r := record.(type) {
	case string:
		prefix = r
	case []byte:
		prefix = string(r)
	default:
		return false, "", fmt.Errorf("example: expected string or []byte record, got %T", record)
	}
	if strings.HasPrefix(query.Str, prefix) {
		return true, fmt.Sprintf("prefix %q matched %q", prefix, query.Str), nil
	}
	return false, "", nil
}

// FormatExplainDetail preserves Match details on hit and provides a readable
// summary when no prefix matched.
func (Encoder) FormatExplainDetail(_ *core.Constraint, _ any, records []parser.EncodedRecord, queries []parser.EncodedQuery, matchedDetails []string) string {
	if len(matchedDetails) > 0 {
		return ""
	}
	return fmt.Sprintf("no prefix match (stored_prefixes=%d, query_keys=%d)", len(records), len(queries))
}

func init() {
	parser.RegisterPredicateEncoder(IndexName, func(core.FieldName, core.FieldOption) (parser.PredicateEncoder, error) {
		return Encoder{}, nil
	})
	segment.RegisterIndex(IndexName, segment.IndexDef{
		Reader:  func(b []byte) (segment.IndexReader, error) { return NewPrefixReader(b) },
		Builder: func(env segment.BuilderEnv) segment.IndexBuilder { return NewPrefixBuilder(env) },
		Match:   prefixRecordMatcher,
	})
}
