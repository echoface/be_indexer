package engine_test

import (
	"bytes"
	"testing"

	"github.com/echoface/be_indexer/v2/builder"
	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/engine"
	"github.com/echoface/be_indexer/v2/segment"
)

func buildStrictEngine(t *testing.T) *engine.BooleanEngine {
	t.Helper()
	fields := core.Schema{
		"age": {IndexType: core.IndexNameDefault, Encoder: "number"},
	}
	docs := []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("age", 18)),
	}
	buf := new(bytes.Buffer)
	err := builder.BuildSegmentFromDocs(buf, fields, docs, builder.BuildSegmentFromDocsOptions{})
	if err != nil {
		t.Fatalf("BuildSegmentFromDocs: %v", err)
	}
	seg, err := segment.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatalf("NewSegmentReader: %v", err)
	}
	eng, err := engine.NewBooleanEngine(fields, []*segment.SegmentReader{seg})
	if err != nil {
		t.Fatalf("NewBooleanEngine: %v", err)
	}
	return eng
}

// fieldErrObserver captures OnFieldError callbacks (FieldErrorObserver).
type fieldErrObserver struct {
	errs map[core.FieldName]error
}

func newFieldErrObserver() *fieldErrObserver {
	return &fieldErrObserver{errs: map[core.FieldName]error{}}
}

func (o *fieldErrObserver) OnRetrieveStart(*core.RetrieveContext)      {}
func (o *fieldErrObserver) OnRetrieveEnd(*core.RetrieveContext)        {}
func (o *fieldErrObserver) OnConjunctionMatch(core.DocID, core.ConjID) {}
func (o *fieldErrObserver) OnExcludeSkip(core.DocID)                   {}
func (o *fieldErrObserver) OnCursorInit(int)                           {}
func (o *fieldErrObserver) OnFieldError(f core.FieldName, err error)   { o.errs[f] = err }

// A "number" field queried with a value that cannot be tokenized to a number
// makes Encoder.Query fail. This exercises the strict/lenient boundary.
func badNumberQuery() core.Assignments {
	return core.Assignments{"age": true} // bool is unsupported by ValuesToStrings
}

// Local QueryOption helpers mirroring the root package's WithSkipInvalidFields/
// WithObserver, defined here to keep this test at the engine layer without a
// dependency on the root package.
func withSkipInvalidFields() core.QueryOption {
	return func(ctx *core.RetrieveContext) { ctx.SkipInvalidFields = true }
}

func withObserver(obs core.RetrieveObserver) core.QueryOption {
	return func(ctx *core.RetrieveContext) { ctx.Observer = obs }
}

func TestRetrieve_DefaultFailsOnQueryEncodeError(t *testing.T) {
	eng := buildStrictEngine(t)
	if _, err := eng.Retrieve(badNumberQuery()); err == nil {
		t.Fatal("default retrieve must return the assignment encoding error")
	}
}

func TestRetrieve_SkipInvalidFieldsSkipsEncodeError(t *testing.T) {
	eng := buildStrictEngine(t)
	obs := newFieldErrObserver()
	collector := core.NewDocIDCollector()
	err := eng.RetrieveWithCollector(badNumberQuery(), collector, withSkipInvalidFields(), withObserver(obs))
	if err != nil {
		t.Fatalf("RetrieveWithCollector with SkipInvalidFields must not error, got: %v", err)
	}
	if collector.DocCount() != 0 {
		t.Fatalf("expected empty result, got count %d", collector.DocCount())
	}
	if _, ok := obs.errs["age"]; !ok {
		t.Fatal("expected OnFieldError to report the skipped field error")
	}
}

// A valid query must be unaffected by SkipInvalidFields.
func TestRetrieve_ValidQueryUnaffectedBySkipInvalidFields(t *testing.T) {
	eng := buildStrictEngine(t)
	for _, skip := range []bool{false, true} {
		var opts []core.QueryOption
		if skip {
			opts = append(opts, withSkipInvalidFields())
		}
		res, err := eng.Retrieve(core.Assignments{"age": 18}, opts...)
		if err != nil {
			t.Fatalf("valid query (skip=%v) errored: %v", skip, err)
		}
		if res.Cardinality() != 1 {
			t.Fatalf("valid query (skip=%v) want 1 match, got %d", skip, res.Cardinality())
		}
	}
}

type failingMatchBuilder struct {
	kind  string
	inner segment.IndexBuilder
}

func (b *failingMatchBuilder) AddRecord(record any, entries []core.EntryID) error {
	return b.inner.AddRecord(record, entries)
}

func (b *failingMatchBuilder) Build(bw segment.BlockWriter) error {
	return b.inner.Build(failingMatchBW{kind: b.kind, bw: bw})
}

type failingMatchBW struct {
	kind string
	bw   segment.BlockWriter
}

func (w failingMatchBW) WriteBlock(k string, data []byte) error {
	if k == segment.BlockKindDict {
		k = w.kind
	}
	return w.bw.WriteBlock(k, data)
}

type failingMatchReader struct {
	dict *segment.FlatDict
}

func (r *failingMatchReader) MatchQuery(ctx *segment.BlockContext, field core.FieldName, query core.QueryKey) error {
	if query.Kind == core.QueryKeyString && query.Str == "__bad_key__" {
		return core.ErrUnsupportedPredicate
	}
	return segment.NewDictReader(r.dict).MatchQuery(ctx, field, query)
}

func TestRetrieve_ContainerMatchErrorAlwaysFails(t *testing.T) {
	const kind = "test_engine_match_err_container"
	if !segment.HasIndex(kind) {
		segment.RegisterIndex(kind, segment.IndexDef{
			Builder: func(env segment.BuilderEnv) segment.IndexBuilder {
				return &failingMatchBuilder{kind: kind, inner: segment.NewDictBuilder(env)}
			},
			Reader: func(b []byte) (segment.IndexReader, error) {
				d, err := segment.NewFlatDict(b)
				if err != nil {
					return nil, err
				}
				return &failingMatchReader{dict: d}, nil
			},
			Match: segment.ExactTermMatcher,
		})
	}
	fields := core.Schema{"tag": {IndexType: kind, Encoder: "default"}}
	docs := []*core.Document{
		core.NewDocument(1).AddConjunction(core.NewConjunction().In("tag", "ok")),
	}
	var buf bytes.Buffer
	if err := builder.BuildSegmentFromDocs(&buf, fields, docs, builder.BuildSegmentFromDocsOptions{}); err != nil {
		t.Fatal(err)
	}
	sr, err := segment.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.NewBooleanEngine(fields, []*segment.SegmentReader{sr})
	if err != nil {
		_ = sr.Close()
		t.Fatal(err)
	}
	defer eng.Close()

	for _, q := range []core.Assignments{
		{"tag": "__bad_key__"},
		{"tag": []string{"__bad_key__", "ok"}},
	} {
		if _, err := eng.Retrieve(q); err == nil {
			t.Fatalf("default retrieve(%v) expected container MatchQuery error, got nil", q)
		}
		if _, err := eng.Retrieve(q, withSkipInvalidFields()); err == nil {
			t.Fatalf("retrieve(%v) with SkipInvalidFields must STILL return container MatchQuery error", q)
		}
	}
}
