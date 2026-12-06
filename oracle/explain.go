package oracle

import (
	"fmt"
	"sort"
	"strings"

	"github.com/echoface/be_indexer/core"
	"github.com/echoface/be_indexer/parser"
)

// PredicateStatus explains the outcome of evaluating a single predicate against Assignments.
type PredicateStatus string

const (
	PredicateMatched        PredicateStatus = "matched"
	PredicateMissingField   PredicateStatus = "missing_field"
	PredicateMismatch       PredicateStatus = "mismatch"
	PredicateVetoed         PredicateStatus = "vetoed_by_exclude"
	PredicateNotVetoed      PredicateStatus = "exclude_not_triggered"
	PredicateEncodeError    PredicateStatus = "encode_error"
	PredicateUnindexedField PredicateStatus = "unindexed_field"
)

// PredicateExplain records the evaluation trace for one constraint in a conjunction.
type PredicateExplain struct {
	Field      core.FieldName
	Include    bool
	Operator   core.ValueOp
	Status     PredicateStatus
	Satisfied  bool
	Detail     string
	EncodeErr  error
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
	Matched      bool
	Conjunctions []ConjunctionExplain
}

// String formats a human-readable diagnostic summary explaining why the document
// matched or failed to match.
func (d DocumentExplain) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Document(%d) matched=%v\n", d.DocID, d.Matched)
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

// ExplainDocument evaluates doc against assigns using the exact encoders defined
// in schema (supporting default, number, ext_range, ac_matcher, proximitygeo,
// and custom registered encoders) and returns a structured breakdown of why
// every conjunction and predicate matched, missed, or was vetoed.
func ExplainDocument(schema core.Schema, doc *core.Document, assigns core.Assignments) (DocumentExplain, error) {
	if doc == nil {
		return DocumentExplain{}, fmt.Errorf("nil document")
	}
	codec, err := parser.NewSchemaCodec(schema)
	if err != nil {
		return DocumentExplain{}, err
	}
	res := DocumentExplain{
		DocID:        doc.ID,
		Conjunctions: make([]ConjunctionExplain, 0, len(doc.Cons)),
	}
	for i, conj := range doc.Cons {
		if conj == nil {
			res.Conjunctions = append(res.Conjunctions, ConjunctionExplain{Index: i, Matched: false})
			continue
		}
		ce := ConjunctionExplain{
			Index:   i,
			K:       conj.IncludeCount(),
			Matched: true,
		}
		fields := make([]core.FieldName, 0, len(conj.Constraints))
		for f := range conj.Constraints {
			fields = append(fields, f)
		}
		sort.Strings(fields)

		for _, field := range fields {
			exprs := conj.Constraints[field]
			fc, ok := codec.Field(field)
			for _, expr := range exprs {
				if expr == nil {
					pe := PredicateExplain{
						Field:     field,
						Status:    PredicateEncodeError,
						Satisfied: false,
						Detail:    "nil constraint",
					}
					ce.Predicates = append(ce.Predicates, pe)
					ce.Matched = false
					continue
				}
				if !ok {
					pe := PredicateExplain{
						Field:     field,
						Include:   expr.Incl,
						Operator:  expr.Operator,
						Status:    PredicateUnindexedField,
						Satisfied: false,
						Detail:    "field absent from schema",
					}
					ce.Predicates = append(ce.Predicates, pe)
					ce.Matched = false
					continue
				}
				pe := explainPredicate(fc, expr, assigns)
				ce.Predicates = append(ce.Predicates, pe)
				if !pe.Satisfied {
					ce.Matched = false
				}
			}
		}
		if ce.Matched {
			res.Matched = true
		}
		res.Conjunctions = append(res.Conjunctions, ce)
	}
	return res, nil
}

func explainPredicate(fc parser.FieldCodec, expr *core.Constraint, assigns core.Assignments) PredicateExplain {
	pe := PredicateExplain{
		Field:    fc.Field,
		Include:  expr.Incl,
		Operator: expr.Operator,
	}
	records, err := fc.Encoder.EncodeConstraint(expr)
	if err != nil {
		pe.Status = PredicateEncodeError
		pe.EncodeErr = err
		pe.Detail = fmt.Sprintf("constraint encode: %v", err)
		pe.Satisfied = !expr.Incl
		return pe
	}

	rawVal, present := assigns[fc.Field]
	if !present || rawVal == nil {
		if expr.Incl {
			pe.Status = PredicateMissingField
			pe.Satisfied = false
			pe.Detail = "assignment missing required include field"
		} else {
			pe.Status = PredicateNotVetoed
			pe.Satisfied = true
			pe.Detail = "assignment absent; exclude does not trigger"
		}
		return pe
	}

	queries, err := fc.Encoder.EncodeAssignment(rawVal)
	if err != nil {
		pe.Status = PredicateEncodeError
		pe.EncodeErr = err
		pe.Detail = fmt.Sprintf("assignment encode: %v", err)
		pe.Satisfied = !expr.Incl
		return pe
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
		return pe
	}

	hit := matchEncoded(fc.Option.IndexType, records, queries)
	if expr.Incl {
		if hit {
			pe.Status = PredicateMatched
			pe.Satisfied = true
		} else {
			pe.Status = PredicateMismatch
			pe.Satisfied = false
		}
		return pe
	}
	if hit {
		pe.Status = PredicateVetoed
		pe.Satisfied = false
	} else {
		pe.Status = PredicateNotVetoed
		pe.Satisfied = true
	}
	return pe
}

func matchEncoded(indexType string, records []parser.EncodedRecord, queries []parser.EncodedQuery) bool {
	switch indexType {
	case core.IndexNameExtendRange:
		for _, q := range queries {
			if q.Kind != core.QueryKeyInt64 {
				continue
			}
			pt := q.Int
			for _, rec := range records {
				rr, ok := rec.Record.(core.RangeRecord)
				if ok && rr.Lo <= pt && pt <= rr.Hi {
					return true
				}
			}
		}
		return false
	case core.IndexNameACMatcher:
		for _, q := range queries {
			if q.Kind != core.QueryKeyString {
				continue
			}
			text := q.Str
			for _, rec := range records {
				pat, ok := rec.Record.(string)
				if ok && pat != "" && strings.Contains(text, pat) {
					return true
				}
			}
		}
		return false
	default:
		for _, q := range queries {
			qv := q.Value()
			for _, rec := range records {
				if qv == rec.Record {
					return true
				}
			}
		}
		return false
	}
}
