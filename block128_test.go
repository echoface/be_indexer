package be_indexer_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/echoface/be_indexer"
	_ "github.com/echoface/be_indexer/container/fst"
	_ "github.com/echoface/be_indexer/container/mph"
	"github.com/echoface/be_indexer/core"
)

func bitmapToSortedSlice(s *be_indexer.BitmapDocSet) []core.DocID {
	out := make([]core.DocID, 0, s.Cardinality())
	s.ForEach(func(id core.DocID) { out = append(out, id) })
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func evalCorpusOracle(t *testing.T, schema be_indexer.Schema, docs []*be_indexer.Document, q be_indexer.Assignments) []core.DocID {
	t.Helper()
	var matched []core.DocID
	for _, d := range docs {
		exp, err := be_indexer.ExplainDocument(schema, d, q)
		if err != nil {
			t.Fatalf("ExplainDocument(doc=%d): %v", d.ID, err)
		}
		if exp.Matched {
			matched = append(matched, d.ID)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i] < matched[j] })
	return matched
}

func buildAllContainerCorpus(docCount int) (be_indexer.Schema, []*be_indexer.Document) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"tag":  {IndexType: "mph_dict"},
		"url":  {IndexType: "fst_dict"},
		"kw":   {IndexType: be_indexer.IndexNameACMatcher},
		"age":  {IndexType: be_indexer.IndexNameExtendRange, Encoder: be_indexer.IndexNameExtendRange},
	}

	cities := []string{"bj", "sh", "gz", "sz", "hz"}
	tags := []string{"vip", "new", "promo", "hot", "cold"}
	urls := []string{"/shop/electronics/phone", "/shop/electronics/laptop", "/shop/books/tech", "/news/sports", "/news/finance"}
	kws := []string{"sale", "discount", "flash", "limited", "free"}

	docs := make([]*be_indexer.Document, 0, docCount)
	rng := rand.New(rand.NewSource(2026))
	for i := 0; i < docCount; i++ {
		id := core.DocID(i + 1)
		doc := be_indexer.NewDocument(id)

		// Include wildcard docs (K=0)
		if i%97 == 0 {
			c := be_indexer.NewConjunction()
			c.Exclude("city", "blocked")
			doc.AddConjunctions(c)
			docs = append(docs, doc)
			continue
		}

		// Primary conjunction across multiple containers
		c1 := be_indexer.NewConjunction()
		c1.Include("city", cities[i%len(cities)])
		if i%2 == 0 {
			c1.Include("tag", tags[i%len(tags)])
		}
		if i%3 == 0 {
			c1.Include("url", urls[i%len(urls)])
		}
		if i%4 == 0 {
			c1.Include("kw", kws[i%len(kws)])
		}
		switch i % 5 {
		case 0:
			c1.Between("age", 18, 35)
		case 1:
			c1.Include("age", int64(25)) // point posting >= 128 entries!
		case 2:
			c1.GreaterOrEqual("age", 30)
		case 3:
			c1.LessOrEqual("age", 22)
		case 4:
			c1.Between("age", 20, 40)
			c1.Exclude("city", cities[(i+1)%len(cities)])
		}
		doc.AddConjunctions(c1)

		// Add a second conjunction on some docs (tests Mode 1 conjIndex > 0)
		if i%7 == 0 {
			c2 := be_indexer.NewConjunction()
			c2.Include("city", cities[(i+2)%len(cities)])
			c2.Exclude("tag", tags[rng.Intn(len(tags))])
			doc.AddConjunctions(c2)
		}

		docs = append(docs, doc)
	}
	return schema, docs
}

func TestBlock128_AllFiveContainersAndPerFieldOverrides(t *testing.T) {
	schema, docs := buildAllContainerCorpus(1500)

	variants := []struct {
		name string
		opts be_indexer.BuildSegmentOptions
	}{
		{
			name: "raw",
			opts: be_indexer.BuildSegmentOptions{
				PostingEncoding: be_indexer.PostingEncodingRaw,
			},
		},
		{
			name: "block128_all",
			opts: be_indexer.BuildSegmentOptions{
				PostingEncoding: be_indexer.PostingEncodingBlock128,
			},
		},
		{
			name: "block128_with_raw_overrides",
			opts: be_indexer.BuildSegmentOptions{
				PostingEncoding: be_indexer.PostingEncodingBlock128,
				FieldPostingEncodings: map[be_indexer.FieldName]be_indexer.PostingEncoding{
					"tag": be_indexer.PostingEncodingRaw,
					"age": be_indexer.PostingEncodingRaw,
				},
			},
		},
		{
			name: "raw_with_block128_overrides",
			opts: be_indexer.BuildSegmentOptions{
				PostingEncoding: be_indexer.PostingEncodingRaw,
				FieldPostingEncodings: map[be_indexer.FieldName]be_indexer.PostingEncoding{
					"city": be_indexer.PostingEncodingBlock128,
					"url":  be_indexer.PostingEncodingBlock128,
					"kw":   be_indexer.PostingEncodingBlock128,
				},
			},
		},
	}

	readers := make([]*be_indexer.SegmentReader, len(variants))
	engines := make([]*be_indexer.Engine, len(variants))
	sizes := make([]int, len(variants))

	for i, v := range variants {
		var buf bytes.Buffer
		if err := be_indexer.BuildSegment(&buf, schema, docs, v.opts); err != nil {
			t.Fatalf("%s: BuildSegment failed: %v", v.name, err)
		}
		sizes[i] = buf.Len()
		sr, err := be_indexer.NewSegmentReader(buf.Bytes())
		if err != nil {
			t.Fatalf("%s: NewSegmentReader failed: %v", v.name, err)
		}
		readers[i] = sr
		eng, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{sr})
		if err != nil {
			t.Fatalf("%s: NewEngine failed: %v", v.name, err)
		}
		engines[i] = eng
	}

	// SchemaHash must be identical across all encoding variants.
	for i := 1; i < len(variants); i++ {
		if readers[i].SchemaHash() != readers[0].SchemaHash() {
			t.Fatalf("SchemaHash mismatch: %s=%s vs raw=%s",
				variants[i].name, readers[i].SchemaHash(), readers[0].SchemaHash())
		}
	}
	if sizes[1] >= sizes[0] {
		t.Fatalf("expected block128_all (%d) < raw (%d)", sizes[1], sizes[0])
	}
	t.Logf("segment sizes: raw=%dB, block128_all=%dB (%.2fx), mixed1=%dB, mixed2=%dB",
		sizes[0], sizes[1], float64(sizes[0])/float64(sizes[1]), sizes[2], sizes[3])

	// Verify exact match against oracle across diverse queries (all 5 containers).
	queries := []be_indexer.Assignments{
		{"city": "bj", "tag": "vip", "url": "/shop/electronics/phone", "kw": "big sale today", "age": int64(25)},
		{"city": "sh", "tag": "new", "url": "/shop/books/tech", "kw": "flash discount free", "age": int64(32)},
		{"city": "gz", "age": int64(18)},
		{"city": "sz", "tag": "hot", "age": int64(20)},
		{"city": "hz", "kw": "limited offer", "age": int64(40)},
		{"city": "blocked", "age": int64(25)},
		{"city": []string{"bj", "sh"}, "tag": []string{"vip", "promo"}, "age": []int64{22, 25, 35}},
		{"age": int64(25)},
		{},
	}

	// Build a score source for Top-K parity check too.
	scores := make([]float64, len(docs)+2)
	for i := range docs {
		scores[docs[i].ID] = float64((i*37)%1000) / 10.0
	}
	table := be_indexer.NewDenseScoreTable(0, scores)
	for _, eng := range engines {
		eng.SetScoreSource(table)
	}

	for qi, q := range queries {
		want := evalCorpusOracle(t, schema, docs, q)

		var rawTopK []be_indexer.ScoredDoc
		for vi, eng := range engines {
			gotSet, err := eng.Retrieve(q)
			if err != nil {
				t.Fatalf("query %d variant %s Retrieve failed: %v", qi, variants[vi].name, err)
			}
			got := bitmapToSortedSlice(gotSet)
			if len(got) != len(want) {
				t.Fatalf("query %d variant %s len=%d want=%d", qi, variants[vi].name, len(got), len(want))
			}
			for j := range want {
				if got[j] != want[j] {
					t.Fatalf("query %d variant %s mismatch at %d: got=%d want=%d", qi, variants[vi].name, j, got[j], want[j])
				}
			}

			// Exact Top-K parity across Raw vs Block128 vs mixed overrides.
			tk := be_indexer.NewTopKCollector(10, table)
			if err := eng.RetrieveWithCollector(q, tk); err != nil {
				t.Fatalf("query %d variant %s TopK failed: %v", qi, variants[vi].name, err)
			}
			scored := tk.Scored()
			if vi == 0 {
				rawTopK = scored
			} else if len(scored) != len(rawTopK) {
				t.Fatalf("query %d variant %s TopK len=%d want=%d", qi, variants[vi].name, len(scored), len(rawTopK))
			} else {
				for j := range rawTopK {
					if scored[j] != rawTopK[j] {
						t.Fatalf("query %d variant %s TopK[%d]=%+v want=%+v", qi, variants[vi].name, j, scored[j], rawTopK[j])
					}
				}
			}
		}
	}
}

func TestBlock128_FullCompressedAndDeltaRawInHolder(t *testing.T) {
	root := t.TempDir()
	schema, fullDocs := buildAllContainerCorpus(800)

	// Build Full generation with Block128 + per-field override.
	fb, err := be_indexer.NewFullIndexBuilder(be_indexer.FullIndexBuildOptions{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            schema,
		Options: be_indexer.BuildDirectoryOptions{
			MaxDocsPerSegment: 400,
			PostingEncoding:   be_indexer.PostingEncodingBlock128,
			FieldPostingEncodings: map[be_indexer.FieldName]be_indexer.PostingEncoding{
				"tag": be_indexer.PostingEncodingRaw,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewFullIndexBuilder: %v", err)
	}
	defer fb.Close()
	for _, d := range fullDocs {
		if err := fb.AddDocument(d); err != nil {
			t.Fatalf("AddDocument(%d): %v", d.ID, err)
		}
	}
	fullDesc, err := fb.Build()
	if err != nil {
		t.Fatalf("Full Build: %v", err)
	}

	// Build Delta generation with Raw encoding (mixed encodings across Full & Delta!).
	db, err := be_indexer.NewDeltaIndexBuilder(be_indexer.DeltaIndexBuildOptions{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 100,
		ToWatermarkInclusive:   200,
		Fields:                 schema,
		Options: be_indexer.BuildDirectoryOptions{
			PostingEncoding: be_indexer.PostingEncodingRaw,
		},
	})
	if err != nil {
		t.Fatalf("NewDeltaIndexBuilder: %v", err)
	}
	defer db.Close()

	// Delete doc 10 and upsert doc 20 + new doc 9001
	if err := db.AddMutation(be_indexer.Mutation{Op: be_indexer.MutationDelete, DocID: 10, Version: 1}); err != nil {
		t.Fatal(err)
	}
	up20 := be_indexer.NewDocument(20)
	c20 := be_indexer.NewConjunction()
	c20.Include("city", "bj")
	c20.Include("age", int64(25))
	up20.AddConjunctions(c20)
	if err := db.AddMutation(be_indexer.Mutation{Op: be_indexer.MutationUpsert, DocID: 20, Version: 1, Document: up20}); err != nil {
		t.Fatal(err)
	}
	newDoc := be_indexer.NewDocument(9001)
	cNew := be_indexer.NewConjunction()
	cNew.Include("city", "bj")
	cNew.Include("tag", "vip")
	cNew.Between("age", 20, 30)
	newDoc.AddConjunctions(cNew)
	if err := db.AddMutation(be_indexer.Mutation{Op: be_indexer.MutationUpsert, DocID: 9001, Version: 1, Document: newDoc}); err != nil {
		t.Fatal(err)
	}

	deltaDesc, err := db.Build()
	if err != nil {
		t.Fatalf("Delta Build: %v", err)
	}

	m, err := be_indexer.NewSnapshotManifest(be_indexer.SnapshotManifestRequest{
		IndexName:  "mixed_encoding_idx",
		Generation: 2,
		Fields:     schema,
		Full:       fullDesc,
		Deltas:     []be_indexer.DeltaIndexDescriptor{deltaDesc},
	})
	if err != nil {
		t.Fatalf("NewSnapshotManifest: %v", err)
	}
	if err := be_indexer.PublishManifest(root, "manifest-000002.json", m); err != nil {
		t.Fatalf("PublishManifest: %v", err)
	}

	holder, err := be_indexer.NewIndexHolder(root, schema, be_indexer.LoaderOptions{})
	if err != nil {
		t.Fatalf("NewIndexHolder: %v", err)
	}
	defer holder.Close()

	// Construct expected corpus after delta mutations.
	effective := make([]*be_indexer.Document, 0, len(fullDocs))
	for _, d := range fullDocs {
		if d.ID == 10 {
			continue
		}
		if d.ID == 20 {
			effective = append(effective, up20)
			continue
		}
		effective = append(effective, d)
	}
	effective = append(effective, newDoc)

	q := be_indexer.Assignments{"city": "bj", "tag": "vip", "age": int64(25)}
	gotSet, err := holder.Retrieve(q)
	if err != nil {
		t.Fatalf("holder.Retrieve: %v", err)
	}
	want := evalCorpusOracle(t, schema, effective, q)
	got := bitmapToSortedSlice(gotSet)
	if len(got) != len(want) {
		t.Fatalf("len=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mismatch at %d: got=%d want=%d", i, got[i], want[i])
		}
	}
}

func TestBlock128_OptionValidation(t *testing.T) {
	schema := be_indexer.Schema{"city": {IndexType: be_indexer.IndexNameDefault}}
	doc := be_indexer.NewDocument(1)
	c := be_indexer.NewConjunction()
	c.Include("city", "bj")
	doc.AddConjunctions(c)

	var buf bytes.Buffer
	if err := be_indexer.BuildSegment(&buf, schema, []*be_indexer.Document{doc}, be_indexer.BuildSegmentOptions{
		PostingEncoding: be_indexer.PostingEncoding(99),
	}); err == nil {
		t.Fatalf("expected error for invalid PostingEncoding")
	}
	if err := be_indexer.BuildSegment(&buf, schema, []*be_indexer.Document{doc}, be_indexer.BuildSegmentOptions{
		FieldPostingEncodings: map[be_indexer.FieldName]be_indexer.PostingEncoding{
			"nonexistent_field": be_indexer.PostingEncodingBlock128,
		},
	}); err == nil {
		t.Fatalf("expected error for unknown field in FieldPostingEncodings")
	}
	if _, err := be_indexer.NewFullIndexBuilder(be_indexer.FullIndexBuildOptions{
		Root:       t.TempDir(),
		Generation: 1,
		Fields:     schema,
		Options: be_indexer.BuildDirectoryOptions{
			FieldPostingEncodings: map[be_indexer.FieldName]be_indexer.PostingEncoding{
				"typo": be_indexer.PostingEncodingBlock128,
			},
		},
	}); err == nil {
		t.Fatalf("expected error for unknown field in FullIndexBuilder FieldPostingEncodings")
	}
}

func BenchmarkBlock128Retrieve(b *testing.B) {
	const N = 50000
	schema := be_indexer.Schema{
		"f1": {IndexType: be_indexer.IndexNameDefault},
		"f2": {IndexType: be_indexer.IndexNameDefault},
		"f3": {IndexType: be_indexer.IndexNameDefault},
		"f4": {IndexType: be_indexer.IndexNameDefault},
	}

	buildDocs := func(snowflake bool) []*be_indexer.Document {
		rng := rand.New(rand.NewSource(99))
		docs := make([]*be_indexer.Document, N)
		curID := int64(1)
		for i := 0; i < N; i++ {
			if snowflake {
				curID += int64(rng.Intn(1<<20) + 1)
			} else {
				curID = int64(i + 1)
			}
			d := be_indexer.NewDocument(core.DocID(curID))
			c := be_indexer.NewConjunction()
			c.Include("f1", fmt.Sprintf("v%d", i%10))
			c.Include("f2", fmt.Sprintf("v%d", i%20))
			c.Include("f3", fmt.Sprintf("v%d", i%50))
			if i%5 == 0 {
				c.Include("f4", fmt.Sprintf("v%d", i%100))
			}
			d.AddConjunctions(c)
			docs[i] = d
		}
		return docs
	}

	datasets := []struct {
		name      string
		snowflake bool
	}{
		{"Seq50k", false},
		{"Snowflake50k", true},
	}

	qNarrow := be_indexer.Assignments{"f1": "v0", "f2": "v0", "f3": "v0", "f4": "v0"}
	qWide := be_indexer.Assignments{"f1": "v0", "f2": "v0", "f3": "v0"}

	for _, ds := range datasets {
		docs := buildDocs(ds.snowflake)
		var rawBuf, blkBuf bytes.Buffer
		if err := be_indexer.BuildSegment(&rawBuf, schema, docs, be_indexer.BuildSegmentOptions{
			PostingEncoding: be_indexer.PostingEncodingRaw,
		}); err != nil {
			b.Fatal(err)
		}
		if err := be_indexer.BuildSegment(&blkBuf, schema, docs, be_indexer.BuildSegmentOptions{
			PostingEncoding: be_indexer.PostingEncodingBlock128,
		}); err != nil {
			b.Fatal(err)
		}

		srRaw, err := be_indexer.NewSegmentReader(rawBuf.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		srBlk, err := be_indexer.NewSegmentReader(blkBuf.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		engRaw, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{srRaw})
		if err != nil {
			b.Fatal(err)
		}
		engBlk, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{srBlk})
		if err != nil {
			b.Fatal(err)
		}

		b.Run(ds.name, func(b *testing.B) {
			b.Logf("%s segment size: raw=%dB, block128=%dB (compression=%.2fx)",
				ds.name, rawBuf.Len(), blkBuf.Len(), float64(rawBuf.Len())/float64(blkBuf.Len()))

			for _, qCase := range []struct {
				name string
				q    be_indexer.Assignments
			}{
				{"Narrow", qNarrow},
				{"Wide", qWide},
			} {
				b.Run("Raw_"+qCase.name, func(b *testing.B) {
					col := core.PickCollector()
					defer core.PutCollector(col)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						col.Reset()
						if err := engRaw.RetrieveWithCollector(qCase.q, col); err != nil {
							b.Fatal(err)
						}
					}
				})
				b.Run("Block128_"+qCase.name, func(b *testing.B) {
					col := core.PickCollector()
					defer core.PutCollector(col)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						col.Reset()
						if err := engBlk.RetrieveWithCollector(qCase.q, col); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
