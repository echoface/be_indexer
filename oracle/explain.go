package oracle

import (
	"fmt"
	"sort"
	"strings"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/parser"
	"github.com/echoface/be_indexer/v2/segment"
)

// PredicateStatus explains the outcome of evaluating a single predicate against Assignments.
type PredicateStatus string

const (
	PredicateMatched           PredicateStatus = "matched"
	PredicateMissingField      PredicateStatus = "missing_field"
	PredicateMismatch          PredicateStatus = "mismatch"
	PredicateVetoed            PredicateStatus = "vetoed_by_exclude"
	PredicateNotVetoed         PredicateStatus = "exclude_not_triggered"
	PredicateEncodeError       PredicateStatus = "encode_error"
	PredicateUnindexedField    PredicateStatus = "unindexed_field"
	PredicateIgnoredUnindexed  PredicateStatus = "ignored_unindexed"
	PredicateInvalidConstraint PredicateStatus = "invalid_constraint"
)

// ExplainOptions configures how ExplainDocument mirrors build and query behavior.
type ExplainOptions struct {
	// IgnoreUnindexedFields mirrors BuildOptions.IgnoreUnindexedFields.
	// When false (default), any constraint referencing a field absent from schema
	// marks the document build-invalid (Valid=false, Matched=false).
	// When true, unindexed fields are dropped before computing K.
	IgnoreUnindexedFields bool
	// SkipInvalidFields mirrors WithSkipInvalidFields().
	// When false (default), any assignment encoding error on a known schema
	// field aborts ExplainDocument immediately. When true, assignment encoding
	// errors skip only that field (suppressing includes and potentially
	// bypassing excludes). Container MatchRecord errors always abort.
	SkipInvalidFields bool
}

// ExplainOption configures ExplainDocument.
type ExplainOption func(*ExplainOptions)

// WithExplainIgnoreUnindexedFields controls whether fields absent from schema
// are dropped before computing K (matching BuildOptions.IgnoreUnindexedFields).
func WithExplainIgnoreUnindexedFields(ignore bool) ExplainOption {
	return func(o *ExplainOptions) { o.IgnoreUnindexedFields = ignore }
}

// WithExplainSkipInvalidFields controls whether known-field assignment
// encoding errors skip the field instead of failing (matching
// WithSkipInvalidFields()). Container MatchRecord errors always fail.
func WithExplainSkipInvalidFields(skip bool) ExplainOption {
	return func(o *ExplainOptions) { o.SkipInvalidFields = skip }
}

// PredicateExplain records the evaluation trace for one constraint in a conjunction.
type PredicateExplain struct {
	Field          core.FieldName
	Include        bool
	Operator       core.ValueOp
	Status         PredicateStatus
	Satisfied      bool
	Detail         string
	MatchedDetails []string
	EncodeErr      error
}

// ConjunctionExplain records the evaluation trace for one AND clause.
type ConjunctionExplain struct {
	Index      int
	K          int
	Matched    bool
	Predicates []PredicateExplain
}

// DocumentExplain records the full evaluation trace for a DNF document.
type DocumentExplain struct {
	DocID        core.DocID
	Valid        bool
	BuildErr     error
	Matched      bool
	Conjunctions []ConjunctionExplain
}

// String formats a human-readable diagnostic summary explaining why the document
// matched, failed to match, or would be rejected during index build.
func (d DocumentExplain) String() string {
	var sb strings.Builder
	if d.Valid {
		fmt.Fprintf(&sb, "Document(%d) valid=true matched=%v\n", d.DocID, d.Matched)
	} else {
		fmt.Fprintf(&sb, "Document(%d) valid=false matched=false (build rejected: %v)\n", d.DocID, d.BuildErr)
	}
	for _, ce := range d.Conjunctions {
		fmt.Fprintf(&sb, "  Conjunction[%d] (K=%d) matched=%v:\n", ce.Index, ce.K, ce.Matched)
		if len(ce.Predicates) == 0 {
			sb.WriteString("    (unconditional wildcard)\n")
			continue
		}
		for _, pe := range ce.Predicates {
			polarity := "INCLUDE"
			if !pe.Include {
				polarity = "EXCLUDE"
			}
			fmt.Fprintf(&sb, "    - %s %s(%s): status=%s satisfied=%v", polarity, pe.Field, opLabel(pe.Operator), pe.Status, pe.Satisfied)
			if pe.Detail != "" {
				fmt.Fprintf(&sb, " (%s)", pe.Detail)
			}
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func opLabel(op core.ValueOp) string {
	switch op {
	case core.ValueOpEQ:
		return "EQ"
	case core.ValueOpGT:
		return ">"
	case core.ValueOpGTE:
		return ">="
	case core.ValueOpLT:
		return "<"
	case core.ValueOpLTE:
		return "<="
	case core.ValueOpBetween:
		return "BETWEEN"
	default:
		return fmt.Sprintf("op(%d)", op)
	}
}

const maxExplainMatchDetails = 8

// ExplainDocument evaluates doc against assigns using the exact encoders and
// registered container matchers defined in schema, returning a structured
// breakdown of why every conjunction and predicate matched, missed, was vetoed,
// or would be rejected at build time.
//
// Setup/schema errors (nil doc, unknown Encoder, unknown IndexType, or a custom
// IndexType registered without IndexDef.Match) return a non-nil error rather
// than silently guessing equality semantics.
//
// Note on mph_dict: ExplainDocument reports exact logical rule semantics
// (ExactTermMatcher); it does not simulate CHD absent-key false positives.
func ExplainDocument(schema core.Schema, doc *core.Document, assigns core.Assignments, opts ...ExplainOption) (DocumentExplain, error) {
	if doc == nil {
		return DocumentExplain{}, fmt.Errorf("nil document")
	}
	var cfg ExplainOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	codec, err := parser.NewSchemaCodec(schema)
	if err != nil {
		return DocumentExplain{}, err
	}
	schemaFields := make([]core.SchemaField, 0, len(codec.Fields()))
	for _, fc := range codec.Fields() {
		schemaFields = append(schemaFields, core.SchemaField{Field: fc.Field, Option: fc.Option})
	}
	if err := segment.ValidateExplainable(schemaFields); err != nil {
		return DocumentExplain{}, err
	}

	// Mirror fail-fast default query behavior: validate every indexed assignment
	// field eagerly in deterministic key order unless SkipInvalidFields is set,
	// even when doc does not reference that schema field.
	if !cfg.SkipInvalidFields && len(assigns) > 0 {
		assignFields := make([]core.FieldName, 0, len(assigns))
		for f := range assigns {
			assignFields = append(assignFields, f)
		}
		sort.Strings(assignFields)
		for _, f := range assignFields {
			fc, indexed := codec.Field(f)
			if !indexed {
				continue
			}
			if _, err := fc.Encoder.EncodeAssignment(assigns[f]); err != nil {
				return DocumentExplain{}, fmt.Errorf("field %s query encode: %w", f, err)
			}
		}
	}

	res := DocumentExplain{
		DocID:        doc.ID,
		Valid:        true,
		Conjunctions: make([]ConjunctionExplain, 0, len(doc.Cons)),
	}
	recordBuildErr := func(err error) {
		if err != nil && res.BuildErr == nil {
			res.BuildErr = err
		}
		res.Valid = false
	}

	if !core.ValidDocID(doc.ID) {
		recordBuildErr(fmt.Errorf("invalid doc id %d: exceeds 43-bit encoding range", doc.ID))
	}
	if len(doc.Cons) >= 256 {
		recordBuildErr(fmt.Errorf("doc %d has too many conjunctions: %d >= 256", doc.ID, len(doc.Cons)))
	}

	for i, conj := range doc.Cons {
		if conj == nil {
			recordBuildErr(fmt.Errorf("doc %d conjunction %d is nil", doc.ID, i))
			res.Conjunctions = append(res.Conjunctions, ConjunctionExplain{Index: i, Matched: false})
			continue
		}
		ce := ConjunctionExplain{
			Index:   i,
			Matched: true,
		}
		fields := make([]core.FieldName, 0, len(conj.Constraints))
		for f := range conj.Constraints {
			fields = append(fields, f)
		}
		sort.Strings(fields)

		for _, field := range fields {
			exprs := conj.Constraints[field]
			fc, indexed := codec.Field(field)
			includeCount := 0
			for _, expr := range exprs {
				if expr == nil {
					err := fmt.Errorf("doc %d conjunction %d field %q has a nil constraint", doc.ID, i, field)
					recordBuildErr(err)
					ce.Predicates = append(ce.Predicates, PredicateExplain{
						Field:     field,
						Status:    PredicateEncodeError,
						Satisfied: false,
						Detail:    "nil constraint (build would reject)",
						EncodeErr: err,
					})
					ce.Matched = false
					continue
				}
				if !indexed {
					if cfg.IgnoreUnindexedFields {
						ce.Predicates = append(ce.Predicates, PredicateExplain{
							Field:     field,
							Include:   expr.Incl,
							Operator:  expr.Operator,
							Status:    PredicateIgnoredUnindexed,
							Satisfied: true,
							Detail:    "field absent from schema (ignored per IgnoreUnindexedFields)",
						})
						continue
					}
					err := fmt.Errorf("doc %d conjunction %d references unindexed field %q", doc.ID, i, field)
					recordBuildErr(err)
					ce.Predicates = append(ce.Predicates, PredicateExplain{
						Field:     field,
						Include:   expr.Incl,
						Operator:  expr.Operator,
						Status:    PredicateUnindexedField,
						Satisfied: false,
						Detail:    "field absent from schema (build would reject)",
						EncodeErr: err,
					})
					ce.Matched = false
					continue
				}

				if expr.Incl {
					includeCount++
					if includeCount == 1 {
						ce.K++
					}
					if includeCount > 1 {
						err := fmt.Errorf("doc %d conjunction %d field %q has multiple include constraints", doc.ID, i, field)
						recordBuildErr(err)
						ce.Predicates = append(ce.Predicates, PredicateExplain{
							Field:     field,
							Include:   true,
							Operator:  expr.Operator,
							Status:    PredicateInvalidConstraint,
							Satisfied: false,
							Detail:    "duplicate include constraint on same field (build would reject)",
							EncodeErr: err,
						})
						ce.Matched = false
						continue
					}
				}

				pe, buildErr, queryErr := explainPredicate(fc, expr, assigns, cfg)
				if queryErr != nil {
					return DocumentExplain{}, queryErr
				}
				if buildErr != nil {
					recordBuildErr(buildErr)
				}
				ce.Predicates = append(ce.Predicates, pe)
				if !pe.Satisfied {
					ce.Matched = false
				}
			}
		}

		if !core.ValidIdxOrSize(ce.K) {
			recordBuildErr(fmt.Errorf("doc %d conjunction %d invalid K=%d (>= 256)", doc.ID, i, ce.K))
			ce.Matched = false
		}
		if ce.Matched {
			res.Matched = true
		}
		res.Conjunctions = append(res.Conjunctions, ce)
	}

	// A document that fails build validation cannot enter the index and therefore
	// can never match at serving time.
	if !res.Valid {
		res.Matched = false
	}
	return res, nil
}

func explainPredicate(
	fc parser.FieldCodec,
	expr *core.Constraint,
	assigns core.Assignments,
	cfg ExplainOptions,
) (pe PredicateExplain, buildErr error, queryErr error) {
	pe = PredicateExplain{
		Field:    fc.Field,
		Include:  expr.Incl,
		Operator: expr.Operator,
	}

	// 1. Build-side constraint encoding: failure rejects the entire document atomically.
	records, err := fc.Encoder.EncodeConstraint(expr)
	if err != nil {
		buildErr = fmt.Errorf("field %s encode predicate: %w", fc.Field, err)
		pe.Status = PredicateEncodeError
		pe.EncodeErr = err
		pe.Satisfied = false
		pe.Detail = fmt.Sprintf("constraint encode failed (build would reject): %v", err)
		return pe, buildErr, nil
	}
	if len(records) == 0 {
		err := fmt.Errorf("field %s: %w", fc.Field, core.ErrEmptyConstraint)
		pe.Status = PredicateInvalidConstraint
		pe.Satisfied = false
		pe.EncodeErr = err
		pe.Detail = fmt.Sprintf("constraint encoded to 0 records (build would reject): %v", err)
		return pe, err, nil
	}

	// 2. Query-side assignment lookup & encoding.
	rawVal, present := assigns[fc.Field]
	if !present {
		if expr.Incl {
			pe.Status = PredicateMissingField
			pe.Satisfied = false
			pe.Detail = "assignment missing required include field"
		} else {
			pe.Status = PredicateNotVetoed
			pe.Satisfied = true
			pe.Detail = "assignment absent; exclude does not trigger"
		}
		return pe, nil, nil
	}

	queries, err := fc.Encoder.EncodeAssignment(rawVal)
	if err != nil {
		if !cfg.SkipInvalidFields {
			return pe, nil, fmt.Errorf("field %s query encode: %w", fc.Field, err)
		}
		pe.Status = PredicateEncodeError
		pe.EncodeErr = err
		if expr.Incl {
			pe.Satisfied = false
			pe.Detail = fmt.Sprintf("assignment encode failed (skipped via SkipInvalidFields; include suppressed): %v", err)
		} else {
			pe.Satisfied = true
			pe.Detail = fmt.Sprintf("assignment encode failed (skipped via SkipInvalidFields; exclude bypassed): %v", err)
		}
		return pe, nil, nil
	}
	if len(queries) == 0 {
		if expr.Incl {
			pe.Status = PredicateMissingField
			pe.Satisfied = false
			pe.Detail = "assignment encoded to empty value set"
		} else {
			pe.Status = PredicateNotVetoed
			pe.Satisfied = true
			pe.Detail = "assignment empty; exclude does not trigger"
		}
		return pe, nil, nil
	}

	// 3. Container-defined pairwise (record, query) matching.
	// Container match errors are always hard failures (never skipped).
	details, matchErr := matchEncodedRecords(fc.Option.IndexType, records, queries)
	if matchErr != nil {
		return pe, nil, fmt.Errorf("field %s index query: %w", fc.Field, matchErr)
	}

	hit := len(details) > 0
	if hit {
		pe.MatchedDetails = details
		pe.Detail = formatMatchDetails(details)
	}
	if formatter, ok := fc.Encoder.(parser.ExplainDetailFormatter); ok {
		if custom := formatter.FormatExplainDetail(expr, rawVal, records, queries, pe.MatchedDetails); custom != "" {
			pe.Detail = custom
		}
	}
	if expr.Incl {
		if hit {
			pe.Status = PredicateMatched
			pe.Satisfied = true
		} else {
			pe.Status = PredicateMismatch
			pe.Satisfied = false
		}
		return pe, nil, nil
	}
	if hit {
		pe.Status = PredicateVetoed
		pe.Satisfied = false
	} else {
		pe.Status = PredicateNotVetoed
		pe.Satisfied = true
	}
	return pe, nil, nil
}

func matchEncodedRecords(indexType string, records []parser.EncodedRecord, queries []parser.EncodedQuery) ([]string, error) {
	var details []string
	seen := make(map[string]struct{})
	for _, q := range queries {
		for _, rec := range records {
			matched, detail, err := segment.MatchRecord(indexType, rec.Record, q)
			if err != nil {
				return nil, err
			}
			if !matched {
				continue
			}
			if detail == "" {
				detail = "matched"
			}
			if _, dup := seen[detail]; !dup {
				seen[detail] = struct{}{}
				details = append(details, detail)
			}
		}
	}
	return details, nil
}

func formatMatchDetails(details []string) string {
	if len(details) <= maxExplainMatchDetails {
		return strings.Join(details, "; ")
	}
	return fmt.Sprintf("%s; ... (+%d more)", strings.Join(details[:maxExplainMatchDetails], "; "), len(details)-maxExplainMatchDetails)
}
