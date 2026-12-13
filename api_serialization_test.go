package be_indexer_test

import (
	"encoding/json"
	"testing"

	be "github.com/echoface/be_indexer/v2"
	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/segment"
	. "github.com/smartystreets/goconvey/convey"
)

func TestRenamedAPISerialization(t *testing.T) {
	Convey("Existing document and flattened predicate JSON keep their format", t, func() {
		const documentJSON = `{"id":-7,"version":0,"cons":[{"predicates":{"age":[{"inc":true,"value":[18,35],"operator":3}],"city":[{"inc":true,"value":["bj","sh"]}]}}]}`
		doc := be.NewDocument(-7).AddConjunction(be.NewConjunction().Between("age", 18, 35).Include("city", []string{"bj", "sh"}))
		encoded, err := json.Marshal(doc)
		So(err, ShouldBeNil)
		So(string(encoded), ShouldEqual, documentJSON)

		var restored be.Document
		So(json.Unmarshal([]byte(documentJSON), &restored), ShouldBeNil)
		So(restored.Cons[0].Constraints["age"][0].Operator, ShouldEqual, be.ValueOpBetween)
		So(restored.Cons[0].FieldCount(), ShouldEqual, 2)
		So(restored.Cons[0].IncludeCount(), ShouldEqual, 2)
		encoded, err = json.Marshal(restored)
		So(err, ShouldBeNil)
		So(string(encoded), ShouldEqual, documentJSON)

		predicate := &core.Predicate{Field: "age", Constraint: core.NewConstraint(be.ValueOpLT, int64(55), false)}
		encoded, err = json.Marshal(predicate)
		So(err, ShouldBeNil)
		So(string(encoded), ShouldEqual, `{"inc":false,"value":55,"operator":2,"field":"age"}`)
	})

	Convey("ManifestStats JSON encodes factual counts cleanly", t, func() {
		m := be.Manifest{
			Generation: 2,
			Full: be.FullIndexDescriptor{
				Generation: 1,
				Segments:   []be.SegmentDescriptor{{DocCount: 100, Size: 2048}},
			},
			Deltas: []be.DeltaIndexDescriptor{{
				Generation:      2,
				ChangedDocCount: 5,
				DeletedDocCount: 2,
				Segments:        []be.SegmentDescriptor{{DocCount: 3, Size: 512}},
			}},
		}
		stats := m.Stats()
		encoded, err := json.Marshal(stats)
		So(err, ShouldBeNil)
		var decoded be.ManifestStats
		So(json.Unmarshal(encoded, &decoded), ShouldBeNil)
		So(decoded, ShouldResemble, stats)
	})

	Convey("Build options and block contexts serialize cleanly", t, func() {
		var dirOpts be.BuildDirectoryOptions
		So(json.Unmarshal([]byte(`{"MaxSpillBufferBytes":67108864}`), &dirOpts), ShouldBeNil)
		So(dirOpts.MaxSpillBufferBytes, ShouldEqual, int64(67108864))

		var segOpts segment.SegmentBuilderOptions
		So(json.Unmarshal([]byte(`{"MaxBufferBytes":1048576}`), &segOpts), ShouldBeNil)
		So(segOpts.MaxBufferBytes, ShouldEqual, int64(1048576))

		var ctx segment.BlockContext
		So(json.Unmarshal([]byte(`{"Pl":"AQID"}`), &ctx), ShouldBeNil)
		So(ctx.PostingBlock, ShouldResemble, []byte{1, 2, 3})
		encoded, err := json.Marshal(ctx)
		So(err, ShouldBeNil)
		So(string(encoded), ShouldEqual, `{"Pl":"AQID"}`)
	})
}
