// Package geo provides radius-based geo targeting ("within R meters of a
// point") on top of the standard term dictionary — no custom container.
//
// Build: the circle (lat, lng, radius) is expanded into a covering set of
// geohash cells via proximityhash; each cell code is stored as a plain term
// posting in the field's FlatDict / FlatPostingList.
//
// Query: the query point (lat, lng) is geohash-encoded at max precision and
// expanded into all prefixes of length [minPrecision, maxQueryPrecision];
// each prefix is a normal term lookup. A non-empty intersection between the
// query prefixes and any stored covering cell yields a candidate.
//
// Registration: only a PredicateEncoder is registered (encoder name
// "proximitygeo"). No segment.RegisterIndex call — the segment writers
// skip container-block building for unregistered kinds, so the field is a
// pure dictionary field.
package geo

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/echoface/proximityhash"
	"github.com/mmcloughlin/geohash"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/internal/util"
	"github.com/echoface/be_indexer/v2/parser"
)

// EncoderName is the predicate encoder name registered under this package.
const EncoderName = "proximitygeo"

const (
	minPrecision      = 3
	maxQueryPrecision = 8
	maxRadiusMeters   = 1_000_000
)

// GeoParam is the build-time predicate value: circle center and radius in meters.
type GeoParam struct {
	Lat    float64
	Lng    float64
	Radius int // meters, (0, maxRadiusMeters]
}

// GeoQuery is the query-time assignment value: a point.
type GeoQuery struct {
	Lat float64
	Lng float64
}

var precisionTable = []struct {
	precision int
	meters    float64
}{
	{3, 156_500},
	{4, 39_100},
	{5, 4_900},
	{6, 1_200},
	{7, 152},
	{8, 38},
}

// PrecisionForRadius picks the coarsest precision whose cell width is at most
// radius/2, so the over-coverage error (~half cell diagonal) stays a bounded
// fraction of the radius. Falls back to the finest precision for tiny radii.
func PrecisionForRadius(radiusMeters int) int {
	half := float64(radiusMeters) / 2
	for _, pt := range precisionTable {
		if pt.meters <= half {
			return pt.precision
		}
	}
	return maxQueryPrecision
}

// Encoder implements parser.PredicateEncoder, parser.AssignmentAppender, and
// parser.ExplainDetailFormatter for proximitygeo fields.
type Encoder struct{}

var (
	_ parser.PredicateEncoder       = Encoder{}
	_ parser.AssignmentAppender     = Encoder{}
	_ parser.ExplainDetailFormatter = Encoder{}
)

func extractGeoParams(value any) ([]GeoParam, error) {
	switch v := value.(type) {
	case GeoParam:
		return []GeoParam{v}, nil
	case *GeoParam:
		if v == nil {
			return nil, fmt.Errorf("proximitygeo: nil *geo.GeoParam")
		}
		return []GeoParam{*v}, nil
	case []GeoParam:
		if len(v) == 0 {
			return nil, fmt.Errorf("%w: proximitygeo: empty []geo.GeoParam", core.ErrEmptyConstraint)
		}
		return v, nil
	default:
		return nil, fmt.Errorf("proximitygeo: expected geo.GeoParam, *geo.GeoParam, or []geo.GeoParam, got %T", value)
	}
}

func extractGeoQueries(value any) ([]GeoQuery, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case GeoQuery:
		return []GeoQuery{v}, nil
	case *GeoQuery:
		if v == nil {
			return nil, nil
		}
		return []GeoQuery{*v}, nil
	case []GeoQuery:
		if len(v) == 0 {
			return nil, nil
		}
		return v, nil
	default:
		return nil, fmt.Errorf("proximitygeo: expected geo.GeoQuery, *geo.GeoQuery, or []geo.GeoQuery, got %T", value)
	}
}

// EncodeConstraint expands one or more circles into covering geohash cells and
// emits one plain term posting per unique cell. Output is deduplicated and
// sorted so built segments stay deterministic.
func (e Encoder) EncodeConstraint(expr *core.Constraint) ([]parser.EncodedRecord, error) {
	if expr == nil {
		return nil, fmt.Errorf("proximitygeo: nil value expression")
	}
	if expr.Operator != core.ValueOpEQ {
		return nil, fmt.Errorf("%w: proximitygeo encoder only supports EQ, got %d", core.ErrUnsupportedPredicate, expr.Operator)
	}
	params, err := extractGeoParams(expr.Value)
	if err != nil {
		return nil, err
	}

	var allCodes []string
	for _, param := range params {
		if err := validateLatLng(param.Lat, param.Lng); err != nil {
			return nil, err
		}
		if param.Radius <= 0 || param.Radius > maxRadiusMeters {
			return nil, fmt.Errorf("proximitygeo: radius %d out of range (0, %d]", param.Radius, maxRadiusMeters)
		}
		prec := PrecisionForRadius(param.Radius)
		codes := proximityhash.CreateGeohash(param.Lat, param.Lng, float64(param.Radius), uint(prec))
		codes = proximityhash.CompressGeoHash(codes, minPrecision, prec)
		allCodes = append(allCodes, codes...)
	}
	allCodes = util.DistinctString(allCodes)
	if len(allCodes) == 0 {
		return nil, fmt.Errorf("%w: proximitygeo: empty covering cells", core.ErrEmptyConstraint)
	}
	sort.Strings(allCodes)

	out := make([]parser.EncodedRecord, 0, len(allCodes))
	for _, c := range allCodes {
		out = append(out, parser.EncodedRecord{Record: c})
	}
	return out, nil
}

// EncodeAssignment geohash-encodes one or more points at max precision and emits
// unique prefix term lookups in [minPrecision, maxQueryPrecision].
func (e Encoder) EncodeAssignment(value interface{}) ([]parser.EncodedQuery, error) {
	return e.AppendAssignment(value, nil)
}

func (e Encoder) AppendAssignment(value interface{}, dst []parser.EncodedQuery) ([]parser.EncodedQuery, error) {
	queries, err := extractGeoQueries(value)
	if err != nil {
		return dst, err
	}
	if len(queries) == 0 {
		return dst, nil
	}
	for _, q := range queries {
		if err := validateLatLng(q.Lat, q.Lng); err != nil {
			return dst, err
		}
	}
	if len(queries) == 1 {
		gh := geohash.EncodeWithPrecision(queries[0].Lat, queries[0].Lng, maxQueryPrecision)
		for p := minPrecision; p <= len(gh); p++ {
			dst = append(dst, core.StringQueryKey(gh[:p]))
		}
		return dst, nil
	}
	seen := make(map[string]struct{}, len(queries)*(maxQueryPrecision-minPrecision+1))
	for _, q := range queries {
		gh := geohash.EncodeWithPrecision(q.Lat, q.Lng, maxQueryPrecision)
		for p := minPrecision; p <= len(gh); p++ {
			prefix := gh[:p]
			if _, ok := seen[prefix]; ok {
				continue
			}
			seen[prefix] = struct{}{}
			dst = append(dst, core.StringQueryKey(prefix))
		}
	}
	return dst, nil
}

// FormatExplainDetail provides geo-aware human-readable ExplainDocument details
// (center/radius/precision, query geohash, and matched/missed cell summary)
// without influencing hit/miss decisions (which come solely from ExactTermMatcher).
func (e Encoder) FormatExplainDetail(expr *core.Constraint, rawAssignment any, records []parser.EncodedRecord, queries []parser.EncodedQuery, matchedDetails []string) string {
	targetSummary := fmt.Sprintf("cells=%d", len(records))
	if params, err := extractGeoParams(expr.Value); err == nil {
		if len(params) == 1 {
			p := params[0]
			targetSummary = fmt.Sprintf("target=(%.4f,%.4f,r=%dm,prec=%d,cells=%d)",
				p.Lat, p.Lng, p.Radius, PrecisionForRadius(p.Radius), len(records))
		} else if len(params) > 1 {
			targetSummary = fmt.Sprintf("targets=%d(cells=%d)", len(params), len(records))
		}
	}

	querySummary := fmt.Sprintf("prefixes=%d", len(queries))
	if qs, err := extractGeoQueries(rawAssignment); err == nil {
		if len(qs) == 1 {
			gh := geohash.EncodeWithPrecision(qs[0].Lat, qs[0].Lng, maxQueryPrecision)
			querySummary = fmt.Sprintf("query=(%.4f,%.4f,gh=%q)", qs[0].Lat, qs[0].Lng, gh)
		} else if len(qs) > 1 {
			querySummary = fmt.Sprintf("queries=%d(prefixes=%d)", len(qs), len(queries))
		}
	}

	if len(matchedDetails) == 0 {
		return fmt.Sprintf("no geohash intersection (%s vs %s)", querySummary, targetSummary)
	}

	cells := make([]string, 0, len(matchedDetails))
	for _, d := range matchedDetails {
		c := strings.TrimPrefix(d, "matched term ")
		cells = append(cells, c)
	}
	const maxShown = 6
	cellStr := strings.Join(cells, ", ")
	if len(cells) > maxShown {
		cellStr = fmt.Sprintf("%s, ... (+%d more)", strings.Join(cells[:maxShown], ", "), len(cells)-maxShown)
	}
	if expr.Incl {
		return fmt.Sprintf("matched cell(s) [%s] (%s -> %s)", cellStr, querySummary, targetSummary)
	}
	return fmt.Sprintf("vetoed by cell(s) [%s] (%s -> %s)", cellStr, querySummary, targetSummary)
}

func validateLatLng(lat, lng float64) error {
	if math.IsNaN(lat) || math.IsNaN(lng) || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return fmt.Errorf("proximitygeo: invalid coordinate (%v, %v)", lat, lng)
	}
	return nil
}

func init() {
	parser.RegisterPredicateEncoder(EncoderName, func(core.FieldName, core.FieldOption) (parser.PredicateEncoder, error) {
		return Encoder{}, nil
	})
}
