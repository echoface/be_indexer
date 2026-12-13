// Command push_builder demonstrates the push-model directory builders
// (FullIndexBuilder / DeltaIndexBuilder) end to end via the root be_indexer API:
//
//  1. Read a "full snapshot" data file and push each line as a Document into a
//     FullIndexBuilder, committing a full index generation directory.
//  2. Read a "delta" data file and push each line as a Mutation into a
//     DeltaIndexBuilder, committing a delta index generation directory.
//  3. Atomically Publish a snapshot generation referencing full + delta.
//  4. Load via NewIndexHolder, inspect Manifest().Stats(), and strictly verify
//     retrieval results against the expected post-merge state.
//
// Run:
//
//	go run ./examples/push_builder
package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	be "github.com/echoface/be_indexer/v2"
	"github.com/echoface/be_indexer/v2/manifest"
)

func fields() be.Schema {
	return be.Schema{
		"city": {Encoder: "number"},
		"age":  {Encoder: "number"},
	}
}

type fullRecord struct {
	docID be.DocID
	city  int
	age   int
}

type deltaRecord struct {
	op      string // upsert | delete
	docID   be.DocID
	version uint64
	city    int
	age     int
}

func main() {
	root, err := os.MkdirTemp("", "push-builder-example-*")
	if err != nil {
		fail("mkdir temp: %v", err)
	}
	defer os.RemoveAll(root)
	fmt.Printf("index root: %s\n", root)

	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		fail("mkdir data: %v", err)
	}
	fullPath := filepath.Join(dataDir, "full.txt")
	deltaPath := filepath.Join(dataDir, "delta.txt")
	writeSampleData(fullPath, deltaPath)

	fullDesc := buildFullIndex(root, fullPath)
	fmt.Printf("full built: gen=%d segments=%d\n", fullDesc.Generation, len(fullDesc.Segments))

	deltaDesc := buildDeltaIndex(root, deltaPath)
	fmt.Printf("delta built: gen=%d changed=%d deleted=%d\n",
		deltaDesc.Generation, deltaDesc.ChangedDocCount, deltaDesc.DeletedDocCount)

	m, err := be.Publish(root, be.PublishRequest{
		IndexName:  "push-builder-example",
		Generation: deltaDesc.Generation,
		Fields:     fields(),
		Full:       fullDesc,
		Deltas:     []be.DeltaIndexDescriptor{deltaDesc},
	})
	if err != nil {
		fail("Publish: %v", err)
	}
	stats := m.Stats()
	fmt.Printf("published gen=%d fullDocs=%d deltaDocs=%d changed=%d deleted=%d\n",
		stats.Generation, stats.FullDocCount, stats.DeltaDocCount, stats.ChangedDocCount, stats.DeletedDocCount)

	verify(root)

	fmt.Println("OK: all retrieval assertions passed")
}

func buildFullIndex(root, fullPath string) be.FullIndexDescriptor {
	b, err := be.NewFullIndexBuilder(be.FullIndexBuildOptions{
		Root:              root,
		Generation:        1,
		SnapshotWatermark: 100,
		Fields:            fields(),
		Options:           be.BuildDirectoryOptions{MaxDocsPerSegment: 2},
		FailMode:          be.FailFast,
	})
	if err != nil {
		fail("NewFullIndexBuilder: %v", err)
	}
	defer b.Close()

	for _, rec := range readFullFile(fullPath) {
		doc := be.NewDocument(rec.docID).AddConjunction(
			be.NewConjunction().In("city", rec.city).In("age", rec.age),
		)
		if err := b.AddDocument(doc); err != nil {
			fail("AddDocument(%d): %v", rec.docID, err)
		}
	}

	desc, err := b.Build()
	if err != nil {
		fail("full Build: %v", err)
	}
	for _, seg := range desc.Segments {
		size, checksum, err := manifest.SHA256File(filepath.Join(root, desc.Path, seg.File))
		if err != nil {
			fail("checksum full segment: %v", err)
		}
		if size != seg.Size || checksum != seg.Checksum {
			fail("full segment %s descriptor does not match file", seg.File)
		}
	}
	return desc
}

func buildDeltaIndex(root, deltaPath string) be.DeltaIndexDescriptor {
	b, err := be.NewDeltaIndexBuilder(be.DeltaIndexBuildOptions{
		Root:                   root,
		Generation:             2,
		FromWatermarkExclusive: 100,
		ToWatermarkInclusive:   110,
		Fields:                 fields(),
		Options:                be.BuildDirectoryOptions{},
		FailMode:               be.FailFast,
		// MaxChangedDocs: 0 => unlimited (default).
	})
	if err != nil {
		fail("NewDeltaIndexBuilder: %v", err)
	}
	defer b.Close()

	for _, rec := range readDeltaFile(deltaPath) {
		var m be.Mutation
		switch rec.op {
		case "upsert":
			doc := be.NewDocument(rec.docID).AddConjunction(
				be.NewConjunction().In("city", rec.city).In("age", rec.age),
			)
			m = be.Mutation{DocID: rec.docID, Version: rec.version, Op: be.MutationUpsert, Document: doc}
		case "delete":
			m = be.Mutation{DocID: rec.docID, Version: rec.version, Op: be.MutationDelete}
		default:
			fail("unknown delta op %q", rec.op)
		}
		if err := b.AddMutation(m); err != nil {
			fail("AddMutation(%d): %v", rec.docID, err)
		}
	}

	desc, err := b.Build()
	if err != nil {
		fail("delta Build: %v", err)
	}
	return desc
}

func verify(root string) {
	holder, err := be.NewIndexHolder(root, fields(), be.LoaderOptions{SegmentLoad: be.SegmentLoadMmapVerify})
	if err != nil {
		fail("NewIndexHolder: %v", err)
	}
	defer holder.Close()

	if holder.Generation() != 2 {
		fail("unexpected holder generation: %d", holder.Generation())
	}

	assertQuery(holder, be.Assignments{"city": 1, "age": 20}, 1)
	assertQuery(holder, be.Assignments{"city": 2, "age": 20}, 3)
	assertQuery(holder, be.Assignments{"city": 2, "age": 30}, 2)
	assertQuery(holder, be.Assignments{"city": 1, "age": 30})
	assertQuery(holder, be.Assignments{"city": 3, "age": 40})
	assertQuery(holder, be.Assignments{"city": 1, "age": 25}, 5)
}

func assertQuery(holder *be.IndexHolder, q be.Assignments, want ...be.DocID) {
	b, err := holder.Retrieve(q)
	if err != nil {
		fail("Retrieve %v: %v", q, err)
	}
	var got be.DocIDList
	b.ForEach(func(id be.DocID) { got = append(got, id) })
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	if len(got) != len(want) {
		fail("query %v: got %v want %v", q, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			fail("query %v: got %v want %v", q, got, want)
		}
	}
	fmt.Printf("  query %v -> %v\n", q, got)
}

func writeSampleData(fullPath, deltaPath string) {
	full := strings.Join([]string{
		"1 1 20",
		"2 1 30",
		"3 2 20",
		"4 3 40",
	}, "\n") + "\n"
	if err := os.WriteFile(fullPath, []byte(full), 0o644); err != nil {
		fail("write full data: %v", err)
	}

	delta := strings.Join([]string{
		"upsert 2 1 2 30",
		"delete 4 1",
		"delete 5 1",
		"upsert 5 2 1 25",
	}, "\n") + "\n"
	if err := os.WriteFile(deltaPath, []byte(delta), 0o644); err != nil {
		fail("write delta data: %v", err)
	}
}

func readFullFile(path string) []fullRecord {
	var out []fullRecord
	eachLine(path, func(f []string) {
		if len(f) != 3 {
			fail("full line needs 3 fields, got %v", f)
		}
		out = append(out, fullRecord{
			docID: be.DocID(atoi(f[0])),
			city:  atoi(f[1]),
			age:   atoi(f[2]),
		})
	})
	return out
}

func readDeltaFile(path string) []deltaRecord {
	var out []deltaRecord
	eachLine(path, func(f []string) {
		if len(f) < 3 {
			fail("delta line needs >=3 fields, got %v", f)
		}
		rec := deltaRecord{
			op:      f[0],
			docID:   be.DocID(atoi(f[1])),
			version: uint64(atoi(f[2])),
		}
		if rec.op == "upsert" {
			if len(f) != 5 {
				fail("upsert delta line needs 5 fields, got %v", f)
			}
			rec.city = atoi(f[3])
			rec.age = atoi(f[4])
		}
		out = append(out, rec)
	})
	return out
}

func eachLine(path string, fn func([]string)) {
	f, err := os.Open(path)
	if err != nil {
		fail("open %s: %v", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fn(strings.Fields(line))
	}
	if err := sc.Err(); err != nil {
		fail("scan %s: %v", path, err)
	}
}

func atoi(s string) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		fail("atoi %q: %v", s, err)
	}
	return v
}

func fail(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
