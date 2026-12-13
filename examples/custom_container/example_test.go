package custom_container_test

import (
	"bytes"
	"encoding/binary"
	"sort"
	"strings"
	"testing"

	"github.com/smartystreets/goconvey/convey"

	be_indexer "github.com/echoface/be_indexer/v2"
	"github.com/echoface/be_indexer/v2/core"
	example "github.com/echoface/be_indexer/v2/examples/custom_container"
	"github.com/echoface/be_indexer/v2/segment"
)

func mustWritePL(t *testing.T, entries core.Entries) []byte {
	t.Helper()
	b, err := segment.EncodeFlatPostingList(entries)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type testBW struct {
	blocks map[string][]byte
}

func newTestBW() *testBW { return &testBW{blocks: make(map[string][]byte)} }
func (w *testBW) WriteBlock(kind string, data []byte) error {
	w.blocks[kind] = data
	return nil
}

func buildPrefix(b *example.PrefixBuilder) ([]byte, error) {
	bw := newTestBW()
	if err := b.Build(bw); err != nil {
		return nil, err
	}
	return bw.blocks[example.IndexName], nil
}

func TestContainerRoundTrip(t *testing.T) {
	convey.Convey("builder -> bytes -> reader -> retrieve", t, func() {
		eidA := core.NewEntryID(core.NewConjID(101, 0, 1), true)
		eidB := core.NewEntryID(core.NewConjID(102, 0, 1), true)

		plA := mustWritePL(t, core.Entries{eidA})
		plB := mustWritePL(t, core.Entries{eidB})
		postingBlock := append(append([]byte{}, plA...), plB...)

		cb := example.NewPrefixBuilder(segment.BuilderEnv{})
		cb.AddPosting("/api", segment.PostingRef{Offset: 0, Count: 1})
		cb.AddPosting("/static", segment.PostingRef{Offset: uint64(len(plA)), Count: 1})
		blob, err := buildPrefix(cb)
		convey.So(err, convey.ShouldBeNil)

		cr, err := example.NewPrefixReader(blob)
		convey.So(err, convey.ShouldBeNil)

		match := func(pl []byte, field core.FieldName, q core.QueryKey) ([]core.PostingIterator, error) {
			var sink segment.CursorSink
			err := cr.MatchQuery(&segment.BlockContext{PostingBlock: pl, Sink: &sink}, field, q)
			return sink.Iters, err
		}

		convey.Convey("prefix hit returns the matching posting", func() {
			iters, err := match(postingBlock, "path", core.StringQueryKey("/api/v1/users"))
			convey.So(err, convey.ShouldBeNil)
			convey.So(len(iters), convey.ShouldEqual, 1)
			convey.So(iters[0].Current(), convey.ShouldEqual, eidA)
		})

		convey.Convey("no prefix match returns nothing", func() {
			iters, err := match(postingBlock, "path", core.StringQueryKey("/other"))
			convey.So(err, convey.ShouldBeNil)
			convey.So(len(iters), convey.ShouldEqual, 0)
		})

		convey.Convey("non-string query is an error", func() {
			_, err := match(postingBlock, "path", core.Int64QueryKey(42))
			convey.So(err, convey.ShouldNotBeNil)
		})

		convey.Convey("truncated or malformed blob is an error", func() {
			_, err := example.NewPrefixReader(blob[:len(blob)-3])
			convey.So(err, convey.ShouldNotBeNil)
			_, err = example.NewPrefixReader([]byte{1})
			convey.So(err, convey.ShouldNotBeNil)

			// Huge count header must fail without OOM allocation.
			var huge [4]byte
			binary.LittleEndian.PutUint32(huge[:], ^uint32(0))
			_, err = example.NewPrefixReader(huge[:])
			convey.So(err, convey.ShouldNotBeNil)

			// Trailing bytes must fail.
			withTrailing := append(append([]byte(nil), blob...), 0x00)
			_, err = example.NewPrefixReader(withTrailing)
			convey.So(err, convey.ShouldNotBeNil)
		})
	})
}

func retrieve(t *testing.T, eng *be_indexer.Engine, assigns be_indexer.Assignments) []be_indexer.DocID {
	t.Helper()
	res, err := eng.Retrieve(assigns)
	if err != nil {
		t.Fatalf("retrieve %+v: %v", assigns, err)
	}
	var ids be_indexer.DocIDList
	res.ForEach(func(id be_indexer.DocID) { ids = append(ids, id) })
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func TestExtensionEndToEnd(t *testing.T) {
	fields := be_indexer.Schema{
		"path": {IndexType: example.IndexName},
		"city": {IndexType: "default"},
	}
	docs := []*be_indexer.Document{
		be_indexer.NewDocument(1).AddConjunction(
			be_indexer.NewConjunction().Include("path", "/api")),
		be_indexer.NewDocument(2).AddConjunction(
			be_indexer.NewConjunction().Include("path", "/static")),
		be_indexer.NewDocument(3).AddConjunction(
			be_indexer.NewConjunction().Include("city", "bj")),
		be_indexer.NewDocument(4).AddConjunction(
			be_indexer.NewConjunction().Include("path", "/api").Include("city", "bj")),
	}

	buf := new(bytes.Buffer)
	err := be_indexer.BuildSegment(buf, fields, docs, be_indexer.BuildSegmentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := be_indexer.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := be_indexer.NewEngine(fields, []*be_indexer.SegmentReader{reader})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	convey.Convey("extension e2e", t, func() {
		convey.Convey("container block exists and answers directly", func() {
			resolved, ok := reader.ResolveField("path")
			convey.So(ok, convey.ShouldBeTrue)
			iters, err := resolved.MatchQuery(example.IndexName, core.StringQueryKey("/api/v1"))
			convey.So(err, convey.ShouldBeNil)
			convey.So(len(iters), convey.ShouldEqual, 1)
		})

		convey.Convey("engine default branch routes custom kind", func() {
			got := retrieve(t, eng, be_indexer.Assignments{"path": "/api/v1/users"})
			convey.So(got, convey.ShouldResemble, []be_indexer.DocID{1})

			got = retrieve(t, eng, be_indexer.Assignments{"path": "/staticfiles/x.css"})
			convey.So(got, convey.ShouldResemble, []be_indexer.DocID{2})

			got = retrieve(t, eng, be_indexer.Assignments{"path": "/nomatch"})
			convey.So(len(got), convey.ShouldEqual, 0)
		})

		convey.Convey("custom container composes with normal fields (K=2)", func() {
			got := retrieve(t, eng, be_indexer.Assignments{"path": "/api/x", "city": "bj"})
			convey.So(got, convey.ShouldResemble, []be_indexer.DocID{1, 3, 4})
		})
	})
}

func TestValidatePostingRefCatchCorruptBlock(t *testing.T) {
	pl := mustWritePL(t, core.Entries{core.NewEntryID(core.NewConjID(1, 0, 1), true)})

	cb := example.NewPrefixBuilder(segment.BuilderEnv{})
	// Point past end of postingBlock.
	cb.AddPosting("/bad", segment.PostingRef{Offset: uint64(len(pl) + 16), Count: 1})
	blob, err := buildPrefix(cb)
	if err != nil {
		t.Fatal(err)
	}
	cr, err := example.NewPrefixReader(blob)
	if err != nil {
		t.Fatal(err)
	}
	validator, ok := cr.(segment.IndexValidator)
	if !ok {
		t.Fatal("PrefixIndex must implement segment.IndexValidator")
	}
	if err := validator.Validate(segment.BlockContext{PostingBlock: pl}); err == nil {
		t.Fatal("expected Validate to fail on out-of-range PostingRef")
	}
}

func TestBlock128AndExplainParity(t *testing.T) {
	fields := be_indexer.Schema{
		"path": {IndexType: example.IndexName, Encoder: example.IndexName},
	}
	// >128 docs hitting "/api" triggers Block128 posting encoding automatically.
	docs := make([]*be_indexer.Document, 0, 200)
	for i := 1; i <= 200; i++ {
		docs = append(docs, be_indexer.NewDocument(be_indexer.DocID(i)).AddConjunction(
			be_indexer.NewConjunction().
				In("path", "/api").
				NotIn("path", "/api/admin"),
		))
	}
	var buf bytes.Buffer
	err := be_indexer.BuildSegment(&buf, fields, docs, be_indexer.BuildSegmentOptions{
		PostingEncoding: be_indexer.PostingEncodingBlock128,
	})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := be_indexer.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := be_indexer.NewEngine(fields, []*be_indexer.SegmentReader{reader})
	if err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	defer eng.Close()

	// Hit case
	got := retrieve(t, eng, be_indexer.Assignments{"path": "/api/v1/users"})
	if len(got) != 200 {
		t.Fatalf("expected 200 docs, got %d", len(got))
	}
	expHit, err := be_indexer.ExplainDocument(fields, docs[0], be_indexer.Assignments{"path": "/api/v1/users"})
	if err != nil || !expHit.Valid || !expHit.Matched {
		t.Fatalf("expected ExplainDocument match, got err=%v exp=%s", err, expHit.String())
	}

	// Miss case uses custom miss FormatExplainDetail
	gotMiss := retrieve(t, eng, be_indexer.Assignments{"path": "/static/app.js"})
	if len(gotMiss) != 0 {
		t.Fatalf("expected 0 docs, got %d", len(gotMiss))
	}
	expMiss, err := be_indexer.ExplainDocument(fields, docs[0], be_indexer.Assignments{"path": "/static/app.js"})
	if err != nil || !expMiss.Valid || expMiss.Matched {
		t.Fatalf("expected ExplainDocument miss, got err=%v exp=%s", err, expMiss.String())
	}
	if !strings.Contains(expMiss.String(), "no prefix match") {
		t.Fatalf("expected custom miss detail in:\n%s", expMiss.String())
	}

	// Exclude veto case
	gotVeto := retrieve(t, eng, be_indexer.Assignments{"path": "/api/admin/panel"})
	if len(gotVeto) != 0 {
		t.Fatalf("expected 0 docs on exclude veto, got %d", len(gotVeto))
	}
	expVeto, err := be_indexer.ExplainDocument(fields, docs[0], be_indexer.Assignments{"path": "/api/admin/panel"})
	if err != nil || !expVeto.Valid || expVeto.Matched {
		t.Fatalf("expected ExplainDocument veto, got err=%v exp=%s", err, expVeto.String())
	}
}
