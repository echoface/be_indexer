// Command extensions demonstrates extending be_indexer with:
//  1. Built-in geo proximity targeting (container/geo, "proximitygeo" encoder over default FlatDict)
//  2. A custom index container + encoder (examples/custom_container, "example_prefix")
//  3. End-to-end Engine.Retrieve and ExplainDocument parity + fail-closed ErrExplainUnsupported
//
// Run:
//
//	go run ./examples/extensions
package main

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/echoface/be_indexer/v2"
	_ "github.com/echoface/be_indexer/v2/container/fst"
	"github.com/echoface/be_indexer/v2/container/geo"
	_ "github.com/echoface/be_indexer/v2/container/mph"
	"github.com/echoface/be_indexer/v2/examples/custom_container"
	"github.com/echoface/be_indexer/v2/segment"
)

func main() {
	// Register a demo container intentionally WITHOUT IndexDef.Match to prove
	// ExplainDocument fails closed with ErrExplainUnsupported.
	const noMatchIndex = "demo_without_explain_matcher"
	segment.RegisterIndex(noMatchIndex, segment.IndexDef{
		Builder: func(env segment.BuilderEnv) segment.IndexBuilder { return segment.NewDictBuilder(env) },
		Reader: func(b []byte) (segment.IndexReader, error) {
			d, err := segment.NewFlatDict(b)
			if err != nil {
				return nil, err
			}
			return segment.NewDictReader(d), nil
		},
	})

	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"age":  {IndexType: be_indexer.IndexNameExtendRange, Encoder: be_indexer.IndexNameExtendRange},
		"loc":  {IndexType: be_indexer.IndexNameDefault, Encoder: geo.EncoderName},
		"path": {IndexType: custom_container.IndexName, Encoder: custom_container.IndexName},
	}

	bjCenter := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}
	doc := be_indexer.NewDocument(101).AddConjunction(
		be_indexer.NewConjunction().
			In("city", "bj").
			Between("age", 18, 35).
			In("loc", bjCenter).
			In("path", "/api").
			NotIn("path", "/api/internal"),
	)

	var buf bytes.Buffer
	if err := be_indexer.BuildSegment(&buf, schema, []*be_indexer.Document{doc}, be_indexer.BuildSegmentOptions{}); err != nil {
		panic(err)
	}
	sr, err := be_indexer.NewSegmentReader(buf.Bytes())
	if err != nil {
		panic(err)
	}
	eng, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{sr})
	if err != nil {
		_ = sr.Close()
		panic(err)
	}
	defer eng.Close()

	scenarios := []struct {
		name    string
		assigns be_indexer.Assignments
		wantHit bool
	}{
		{
			name: "1. All constraints hit (Beijing CBD + /api/v1/feed)",
			assigns: be_indexer.Assignments{
				"city": "bj",
				"age":  26,
				"loc":  geo.GeoQuery{Lat: 39.9080, Lng: 116.4100},
				"path": "/api/v1/feed",
			},
			wantHit: true,
		},
		{
			name: "2. Geo miss (Shanghai point outside Beijing 5km circle)",
			assigns: be_indexer.Assignments{
				"city": "bj",
				"age":  26,
				"loc":  geo.GeoQuery{Lat: 31.2304, Lng: 121.4737},
				"path": "/api/v1/feed",
			},
			wantHit: false,
		},
		{
			name: "3. Custom container Exclude veto (/api/internal/debug)",
			assigns: be_indexer.Assignments{
				"city": "bj",
				"age":  26,
				"loc":  geo.GeoQuery{Lat: 39.9080, Lng: 116.4100},
				"path": "/api/internal/debug",
			},
			wantHit: false,
		},
	}

	for _, sc := range scenarios {
		res, err := eng.Retrieve(sc.assigns)
		if err != nil {
			panic(err)
		}
		realHit := res.Contains(doc.ID)
		exp, err := be_indexer.ExplainDocument(schema, doc, sc.assigns)
		if err != nil {
			panic(err)
		}
		if realHit != sc.wantHit || exp.Matched != realHit {
			panic(fmt.Sprintf("%s parity failed: realHit=%v expMatched=%v want=%v\n%s",
				sc.name, realHit, exp.Matched, sc.wantHit, exp.String()))
		}
		fmt.Printf("=== %s ===\n%s\n", sc.name, exp.String())
	}

	// Verify fail-closed behavior when a custom IndexDef omits Match.
	_, err = be_indexer.ExplainDocument(
		be_indexer.Schema{"f": {IndexType: noMatchIndex}},
		be_indexer.NewDocument(1).AddConjunction(be_indexer.NewConjunction().In("f", "v")),
		be_indexer.Assignments{"f": "v"},
	)
	if !errors.Is(err, be_indexer.ErrExplainUnsupported) {
		panic(fmt.Sprintf("expected ErrExplainUnsupported, got %v", err))
	}
	fmt.Printf("Fail-closed check OK: %v\n", err)
}
