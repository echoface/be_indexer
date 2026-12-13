package geo_test

import (
	"bytes"
	"errors"
	"math"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/mmcloughlin/geohash"

	be_indexer "github.com/echoface/be_indexer/v2"
	"github.com/echoface/be_indexer/v2/container/geo"
	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

func buildCodes(t *testing.T, p geo.GeoParam) []string {
	t.Helper()
	expr := core.NewConstraint(core.ValueOpEQ, p, true)
	postings, err := geo.Encoder{}.EncodeConstraint(&expr)
	if err != nil {
		t.Fatalf("Build(%+v): %v", p, err)
	}
	codes := make([]string, 0, len(postings))
	for _, ep := range postings {
		codes = append(codes, ep.Record.(string))
	}
	return codes
}

func coveredBy(codes []string, lat, lng float64) bool {
	full := geohash.EncodeWithPrecision(lat, lng, 8)
	for _, c := range codes {
		if strings.HasPrefix(full, c) {
			return true
		}
	}
	return false
}

func offsetPoint(lat, lng, dist, theta float64) (float64, float64) {
	const rEarth = 6371000.0
	dLat := (dist * math.Sin(theta) / rEarth) * (180 / math.Pi)
	if math.Abs(math.Cos(lat*math.Pi/180)) < 1e-10 {
		return lat + dLat, lng
	}
	dLng := (dist * math.Cos(theta) / rEarth) * (180 / math.Pi) / math.Cos(lat*math.Pi/180)
	return lat + dLat, lng + dLng
}

func TestPrecisionForRadius(t *testing.T) {
	cases := []struct {
		radius int
		prec   int
	}{
		{1, 8}, {100, 8}, {1000, 7}, {5000, 6},
		{50000, 5}, {200000, 4}, {700000, 3},
	}
	for _, c := range cases {
		if got := geo.PrecisionForRadius(c.radius); got != c.prec {
			t.Fatalf("PrecisionForRadius(%d) = %d, want %d", c.radius, got, c.prec)
		}
	}
}

func TestEncoderBuild(t *testing.T) {
	bj := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}

	codes := buildCodes(t, bj)
	if len(codes) == 0 {
		t.Fatal("expected non-empty covering codes")
	}

	prec := geo.PrecisionForRadius(bj.Radius)
	seen := map[string]struct{}{}
	for i, c := range codes {
		if len(c) < 3 || len(c) > prec {
			t.Fatalf("code %q len=%d out of [3,%d]", c, len(c), prec)
		}
		if i > 0 && !(codes[i-1] < c) {
			t.Fatalf("codes not strictly sorted: %q >= %q", codes[i-1], c)
		}
		seen[c] = struct{}{}
	}
	if len(seen) != len(codes) {
		t.Fatalf("duplicate codes: seen=%d total=%d", len(seen), len(codes))
	}
	if !coveredBy(codes, bj.Lat, bj.Lng) {
		t.Fatal("center point is not covered")
	}
	again := buildCodes(t, bj)
	if len(again) != len(codes) {
		t.Fatalf("non-deterministic build length: %d vs %d", len(again), len(codes))
	}
	for i := range codes {
		if again[i] != codes[i] {
			t.Fatalf("non-deterministic build at %d: %q vs %q", i, again[i], codes[i])
		}
	}

	enc := geo.Encoder{}
	badTypeExpr := core.NewConstraint(core.ValueOpEQ, "not-a-geoparam", true)
	if _, err := enc.EncodeConstraint(&badTypeExpr); err == nil {
		t.Fatal("expected error for wrong type")
	}
	if _, err := enc.EncodeConstraint(nil); err == nil {
		t.Fatal("expected error for nil constraint")
	}
	badOpExpr := core.NewConstraint(core.ValueOpGT, bj, true)
	if _, err := enc.EncodeConstraint(&badOpExpr); !errors.Is(err, core.ErrUnsupportedPredicate) {
		t.Fatalf("expected ErrUnsupportedPredicate for ValueOpGT, got %v", err)
	}

	var nilParam *geo.GeoParam
	nilPtrExpr := core.NewConstraint(core.ValueOpEQ, nilParam, true)
	if _, err := enc.EncodeConstraint(&nilPtrExpr); err == nil {
		t.Fatal("expected error for nil *GeoParam")
	}
	emptySliceExpr := core.NewConstraint(core.ValueOpEQ, []geo.GeoParam{}, true)
	if _, err := enc.EncodeConstraint(&emptySliceExpr); !errors.Is(err, core.ErrEmptyConstraint) {
		t.Fatalf("expected ErrEmptyConstraint for empty []GeoParam, got %v", err)
	}

	sh := geo.GeoParam{Lat: 31.2304, Lng: 121.4737, Radius: 1000}
	ptrExpr := core.NewConstraint(core.ValueOpEQ, &sh, true)
	ptrRecs, err := enc.EncodeConstraint(&ptrExpr)
	if err != nil || len(ptrRecs) == 0 {
		t.Fatalf("*GeoParam encode failed: len=%d err=%v", len(ptrRecs), err)
	}
	multiExpr := core.NewConstraint(core.ValueOpEQ, []geo.GeoParam{bj, sh, bj}, true)
	multiRecs, err := enc.EncodeConstraint(&multiExpr)
	if err != nil {
		t.Fatalf("[]GeoParam encode failed: %v", err)
	}
	if len(multiRecs) <= len(codes) {
		t.Fatalf("expected combined cells > single circle (%d <= %d)", len(multiRecs), len(codes))
	}
	for i := 1; i < len(multiRecs); i++ {
		if !(multiRecs[i-1].Record.(string) < multiRecs[i].Record.(string)) {
			t.Fatalf("[]GeoParam records not strictly sorted/deduped at %d", i)
		}
	}

	bad := []geo.GeoParam{
		{Lat: 39.9, Lng: 116.4, Radius: 0},
		{Lat: 39.9, Lng: 116.4, Radius: -5},
		{Lat: 39.9, Lng: 116.4, Radius: 2_000_000},
		{Lat: 91, Lng: 116.4, Radius: 100},
		{Lat: 39.9, Lng: 181, Radius: 100},
		{Lat: math.NaN(), Lng: 116.4, Radius: 100},
	}
	for _, p := range bad {
		expr := core.NewConstraint(core.ValueOpEQ, p, true)
		if _, err := enc.EncodeConstraint(&expr); err == nil {
			t.Fatalf("expected error for invalid GeoParam %+v", p)
		}
	}
}

func TestEncoderQuery(t *testing.T) {
	out, err := geo.Encoder{}.EncodeAssignment(geo.GeoQuery{Lat: 39.9042, Lng: 116.4074})
	if err != nil {
		t.Fatalf("EncodeAssignment failed: %v", err)
	}
	if len(out) != 6 {
		t.Fatalf("expected 6 prefixes, got %d", len(out))
	}
	full := geohash.EncodeWithPrecision(39.9042, 116.4074, 8)
	for i, q := range out {
		if q.Str != full[:3+i] {
			t.Fatalf("prefix %d = %q, want %q", i, q.Str, full[:3+i])
		}
	}

	if outNil, err := (geo.Encoder{}).EncodeAssignment(nil); err != nil || len(outNil) != 0 {
		t.Fatalf("expected nil query -> empty nil err, got len=%d err=%v", len(outNil), err)
	}
	var nilPtrQ *geo.GeoQuery
	if outNilPtr, err := (geo.Encoder{}).EncodeAssignment(nilPtrQ); err != nil || len(outNilPtr) != 0 {
		t.Fatalf("expected nil *GeoQuery -> empty nil err, got len=%d err=%v", len(outNilPtr), err)
	}
	if outEmpty, err := (geo.Encoder{}).EncodeAssignment([]geo.GeoQuery{}); err != nil || len(outEmpty) != 0 {
		t.Fatalf("expected empty []GeoQuery -> empty nil err, got len=%d err=%v", len(outEmpty), err)
	}
	ptQ := geo.GeoQuery{Lat: 39.9042, Lng: 116.4074}
	outPtr, err := (geo.Encoder{}).EncodeAssignment(&ptQ)
	if err != nil || len(outPtr) != 6 {
		t.Fatalf("expected *GeoQuery -> 6 prefixes, got len=%d err=%v", len(outPtr), err)
	}
	outMulti, err := (geo.Encoder{}).EncodeAssignment([]geo.GeoQuery{ptQ, ptQ})
	if err != nil || len(outMulti) != 6 {
		t.Fatalf("expected deduplicated duplicate []GeoQuery -> 6 prefixes, got len=%d err=%v", len(outMulti), err)
	}

	if _, err := (geo.Encoder{}).EncodeAssignment("nope"); err == nil {
		t.Fatal("expected error for wrong query type")
	}
	if _, err := (geo.Encoder{}).EncodeAssignment(geo.GeoQuery{Lat: math.NaN(), Lng: 0}); err == nil {
		t.Fatal("expected error for NaN coordinate")
	}
}

func TestCoveringProperty(t *testing.T) {
	rnd := rand.New(rand.NewSource(42))
	centers := []geo.GeoParam{
		{Lat: 39.9042, Lng: 116.4074, Radius: 5000},
		{Lat: 31.2304, Lng: 121.4737, Radius: 1000},
		{Lat: -33.8688, Lng: 151.2093, Radius: 50000},
		{Lat: 48.8566, Lng: 2.3522, Radius: 300},
	}
	for _, p := range centers {
		codes := buildCodes(t, p)
		for i := 0; i < 200; i++ {
			dist := 0.8 * float64(p.Radius) * math.Sqrt(rnd.Float64())
			theta := rnd.Float64() * 2 * math.Pi
			lat, lng := offsetPoint(p.Lat, p.Lng, dist, theta)
			if !coveredBy(codes, lat, lng) {
				t.Fatalf("point inside circle (%v,%v) not covered for %+v", lat, lng, p)
			}
		}
		for i := 0; i < 50; i++ {
			dist := float64(p.Radius)*4 + 200000
			theta := rnd.Float64() * 2 * math.Pi
			lat, lng := offsetPoint(p.Lat, p.Lng, dist, theta)
			if coveredBy(codes, lat, lng) {
				t.Fatalf("far point (%v,%v) unexpectedly covered for %+v", lat, lng, p)
			}
		}
	}
}

func TestRegistration(t *testing.T) {
	enc, err := parser.NewPredicateEncoder("loc", core.FieldOption{Encoder: geo.EncoderName})
	if err != nil {
		t.Fatalf("NewPredicateEncoder failed: %v", err)
	}
	if enc == nil {
		t.Fatal("expected non-nil encoder")
	}
	if segment.HasIndex(geo.EncoderName) {
		t.Fatal("proximitygeo should not register a container")
	}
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

func assertDocIDSlice(t *testing.T, got, want []be_indexer.DocID) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
}

func TestGeoEndToEnd(t *testing.T) {
	fields := be_indexer.Schema{
		"location": {Encoder: geo.EncoderName},
		"city":     {IndexType: "default"},
	}

	beijing := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}
	shanghai := geo.GeoParam{Lat: 31.2304, Lng: 121.4737, Radius: 5000}

	docs := []*be_indexer.Document{
		be_indexer.NewDocument(1).AddConjunction(
			be_indexer.NewConjunction().Include("location", beijing)),
		be_indexer.NewDocument(2).AddConjunction(
			be_indexer.NewConjunction().Include("location", shanghai)),
		be_indexer.NewDocument(3).AddConjunction(
			be_indexer.NewConjunction().Include("city", "gz")),
		be_indexer.NewDocument(4).AddConjunction(
			be_indexer.NewConjunction().Include("location", beijing).Include("city", "bj")),
		be_indexer.NewDocument(5).AddConjunction(
			be_indexer.NewConjunction().Include("city", "bj").Exclude("location", beijing)),
		be_indexer.NewDocument(6).AddConjunction(
			be_indexer.NewConjunction().Include("location", geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 1000})),
	}

	buf := new(bytes.Buffer)
	if err := be_indexer.BuildSegment(buf, fields, docs, be_indexer.BuildSegmentOptions{}); err != nil {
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

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{"location": geo.GeoQuery{Lat: 39.9042, Lng: 116.4074}}), []be_indexer.DocID{1, 6})

	got := retrieve(t, eng, be_indexer.Assignments{"location": geo.GeoQuery{Lat: 39.916, Lng: 116.42}})
	has := func(id be_indexer.DocID) bool {
		for _, v := range got {
			if v == id {
				return true
			}
		}
		return false
	}
	if !has(1) || has(2) || has(6) {
		t.Fatalf("unexpected ~1.7km result: %v", got)
	}

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{"location": geo.GeoQuery{Lat: 31.2304, Lng: 121.4737}}), []be_indexer.DocID{2})
	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{"location": geo.GeoQuery{Lat: 0, Lng: 0}}), nil)

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{
		"location": geo.GeoQuery{Lat: 39.9042, Lng: 116.4074},
		"city":     "bj",
	}), []be_indexer.DocID{1, 4, 6})

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{
		"location": geo.GeoQuery{Lat: 39.9042, Lng: 116.4074},
		"city":     "sh",
	}), []be_indexer.DocID{1, 6})

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{
		"location": geo.GeoQuery{Lat: 31.2304, Lng: 121.4737},
		"city":     "bj",
	}), []be_indexer.DocID{2, 5})

	assertDocIDSlice(t, retrieve(t, eng, be_indexer.Assignments{"city": "bj"}), []be_indexer.DocID{5})
}

func TestExplainDocumentGeo(t *testing.T) {
	schema := be_indexer.Schema{
		"city": {IndexType: be_indexer.IndexNameDefault},
		"loc":  {IndexType: be_indexer.IndexNameDefault, Encoder: geo.EncoderName},
	}
	bj := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000}
	doc := be_indexer.NewDocument(42).AddConjunction(
		be_indexer.NewConjunction().
			In("city", "bj").
			In("loc", bj),
	)
	docExcl := be_indexer.NewDocument(43).AddConjunction(
		be_indexer.NewConjunction().
			In("city", "bj").
			NotIn("loc", bj),
	)

	var buf bytes.Buffer
	if err := be_indexer.BuildSegment(&buf, schema, []*be_indexer.Document{doc, docExcl}, be_indexer.BuildSegmentOptions{}); err != nil {
		t.Fatal(err)
	}
	sr, err := be_indexer.NewSegmentReader(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := be_indexer.NewEngine(schema, []*be_indexer.SegmentReader{sr})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. Include hit + Exclude veto
	qHit := be_indexer.Assignments{
		"city": "bj",
		"loc":  geo.GeoQuery{Lat: 39.905, Lng: 116.408},
	}
	realHit := retrieve(t, eng, qHit)
	assertDocIDSlice(t, realHit, []be_indexer.DocID{42})

	exp, err := be_indexer.ExplainDocument(schema, doc, qHit)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Valid || !exp.Matched {
		t.Fatalf("expected Valid=true Matched=true, got:\n%s", exp.String())
	}
	locPE := exp.Conjunctions[0].Predicates[1]
	if locPE.Status != be_indexer.PredicateMatched || !strings.Contains(locPE.Detail, "matched cell(s)") || !strings.Contains(locPE.Detail, "r=5000m") {
		t.Fatalf("expected rich geo hit detail, got: %+v", locPE)
	}
	if len(locPE.MatchedDetails) == 0 {
		t.Fatalf("expected non-empty MatchedDetails on geo hit")
	}

	expExclVeto, err := be_indexer.ExplainDocument(schema, docExcl, qHit)
	if err != nil {
		t.Fatal(err)
	}
	if !expExclVeto.Valid || expExclVeto.Matched {
		t.Fatalf("expected Valid=true Matched=false on Exclude veto, got:\n%s", expExclVeto.String())
	}
	if exclPE := expExclVeto.Conjunctions[0].Predicates[1]; exclPE.Status != be_indexer.PredicateVetoed || !strings.Contains(exclPE.Detail, "vetoed by cell(s)") {
		t.Fatalf("expected rich geo veto detail, got: %+v", exclPE)
	}

	// 2. Include miss + Exclude non-veto (far away in Shanghai)
	qMiss := be_indexer.Assignments{
		"city": "bj",
		"loc":  geo.GeoQuery{Lat: 31.2304, Lng: 121.4737},
	}
	realMiss := retrieve(t, eng, qMiss)
	assertDocIDSlice(t, realMiss, []be_indexer.DocID{43})

	expMiss, err := be_indexer.ExplainDocument(schema, doc, qMiss)
	if err != nil {
		t.Fatal(err)
	}
	if !expMiss.Valid || expMiss.Matched {
		t.Fatalf("expected Valid=true Matched=false, got:\n%s", expMiss.String())
	}
	if missPE := expMiss.Conjunctions[0].Predicates[1]; missPE.Status != be_indexer.PredicateMismatch || !strings.Contains(missPE.Detail, "no geohash intersection") {
		t.Fatalf("expected rich geo miss detail, got: %+v", missPE)
	}

	expExclPass, err := be_indexer.ExplainDocument(schema, docExcl, qMiss)
	if err != nil {
		t.Fatal(err)
	}
	if !expExclPass.Valid || !expExclPass.Matched {
		t.Fatalf("expected Valid=true Matched=true when Exclude does not trigger, got:\n%s", expExclPass.String())
	}

	// 3. Multi-circle constraint & multi-point query + empty nil query parity
	multiDoc := be_indexer.NewDocument(44).AddConjunction(
		be_indexer.NewConjunction().In("loc", []geo.GeoParam{
			bj,
			{Lat: 31.2304, Lng: 121.4737, Radius: 2000},
		}),
	)
	expMulti, err := be_indexer.ExplainDocument(schema, multiDoc, be_indexer.Assignments{
		"loc": []geo.GeoQuery{{Lat: 31.231, Lng: 121.474}},
	})
	if err != nil || !expMulti.Valid || !expMulti.Matched {
		t.Fatalf("multi-circle explain failed: err=%v exp=%s", err, expMulti.String())
	}
	expNilVal, err := be_indexer.ExplainDocument(schema, doc, be_indexer.Assignments{
		"city": "bj",
		"loc":  nil,
	})
	if err != nil || expNilVal.Matched || expNilVal.Conjunctions[0].Predicates[1].Status != be_indexer.PredicateMissingField {
		t.Fatalf("nil geo assignment explain failed: err=%v exp=%s", err, expNilVal.String())
	}
}
