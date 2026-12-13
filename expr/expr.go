// Package expr compiles arbitrary boolean rule trees (AND / OR / NOT / ranges /
// set membership) into normalized DNF Documents accepted by be_indexer.
//
// Key transformations performed automatically:
//   - De Morgan negation push-down (Not(And(a,b)) -> Or(Not(a), Not(b)), etc.)
//   - Inclusive/strict numeric bound normalization (GT/GTE/LT/LTE/Between)
//   - Same-field interval intersection (e.g. age >= 18 AND age < 35 -> Between(18, 34))
//   - Contradiction pruning (e.g. age > 30 AND age < 20 -> unsatisfiable clause dropped)
//   - Controlled DNF expansion with configurable MaxConjunctions guard (< 256)
package expr

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/echoface/be_indexer/v2/core"
	"github.com/echoface/be_indexer/v2/internal/util"
)

const DefaultMaxConjunctions = 255

var (
	ErrClauseExplosion  = errors.New("expr: DNF expansion exceeds max conjunctions")
	ErrInvalidPredicate = errors.New("expr: invalid predicate")
)

// CompileOptions configures AST-to-DNF compilation.
type CompileOptions struct {
	// MaxConjunctions caps emitted DNF conjunctions. Defaults to 255 (engine limit).
	MaxConjunctions int
}

// Expr is an immutable boolean expression AST node.
type Expr interface {
	isExpr()
}

type andExpr struct{ children []Expr }
type orExpr struct{ children []Expr }
type notExpr struct{ child Expr }
type constExpr struct{ value bool }

type eqExpr struct {
	field  core.FieldName
	values core.Values
	incl   bool
}

type rangeExpr struct {
	field core.FieldName
	op    core.ValueOp
	lo    int64
	hi    int64
	incl  bool
}

func (andExpr) isExpr()   {}
func (orExpr) isExpr()    {}
func (notExpr) isExpr()   {}
func (constExpr) isExpr() {}
func (eqExpr) isExpr()    {}
func (rangeExpr) isExpr() {}

// True represents an unconditionally matching rule (empty wildcard conjunction).
func True() Expr { return constExpr{value: true} }

// False represents an unsatisfiable rule (0 conjunctions).
func False() Expr { return constExpr{value: false} }

// And combines child expressions with logical AND. Empty And() is True().
func And(children ...Expr) Expr { return andExpr{children: children} }

// Or combines child expressions with logical OR. Empty Or() is False().
func Or(children ...Expr) Expr { return orExpr{children: children} }

// Not negates a child expression.
func Not(child Expr) Expr { return notExpr{child: child} }

// Eq / In matches when field equals any value in values.
func In(field core.FieldName, values core.Values) Expr {
	return eqExpr{field: field, values: values, incl: true}
}

// NotIn excludes when field equals any value in values.
func NotIn(field core.FieldName, values core.Values) Expr {
	return eqExpr{field: field, values: values, incl: false}
}

// Eq is an alias for In.
func Eq(field core.FieldName, value core.Values) Expr { return In(field, value) }

// GT matches field > v.
func GT(field core.FieldName, v int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpGT, lo: v, incl: true}
}

// GTE matches field >= v.
func GTE(field core.FieldName, v int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpGTE, lo: v, incl: true}
}

// LT matches field < v.
func LT(field core.FieldName, v int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpLT, hi: v, incl: true}
}

// LTE matches field <= v.
func LTE(field core.FieldName, v int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpLTE, hi: v, incl: true}
}

// Between matches lo <= field <= hi.
func Between(field core.FieldName, lo, hi int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpBetween, lo: lo, hi: hi, incl: true}
}

// NotBetween excludes lo <= field <= hi.
func NotBetween(field core.FieldName, lo, hi int64) Expr {
	return rangeExpr{field: field, op: core.ValueOpBetween, lo: lo, hi: hi, incl: false}
}

// Compile compiles an arbitrary boolean expression into a normalized DNF Document.
func Compile(docID core.DocID, root Expr, opts CompileOptions) (*core.Document, error) {
	if !core.ValidDocID(docID) {
		return nil, fmt.Errorf("expr: invalid doc id %d", docID)
	}
	if root == nil {
		return nil, fmt.Errorf("%w: nil expression", ErrInvalidPredicate)
	}
	maxCons := opts.MaxConjunctions
	if maxCons <= 0 || maxCons > DefaultMaxConjunctions {
		maxCons = DefaultMaxConjunctions
	}

	clauses, err := expandDNF(root, false, maxCons)
	if err != nil {
		return nil, err
	}

	doc := core.NewDocument(docID)
	for _, cl := range clauses {
		conj, ok, err := buildNormalizedConjunction(cl)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // contradictory clause pruned
		}
		if len(doc.Cons) >= maxCons {
			return nil, fmt.Errorf("%w: > %d", ErrClauseExplosion, maxCons)
		}
		doc.AddConjunction(conj)
	}
	return doc, nil
}

// literal represents a single atomic constraint in a DNF clause.
type literal struct {
	field   core.FieldName
	isRange bool
	incl    bool
	values  core.Values // when !isRange
	lo, hi  int64       // closed interval when isRange
	empty   bool        // true for degenerate empty interval (e.g. GT(MaxInt64))
}

type clause []literal

func expandDNF(e Expr, negated bool, limit int) ([]clause, error) {
	if e == nil {
		return nil, fmt.Errorf("%w: nil sub-expression", ErrInvalidPredicate)
	}
	switch n := e.(type) {
	case constExpr:
		v := n.value
		if negated {
			v = !v
		}
		if v {
			return []clause{{}}, nil // single empty wildcard clause
		}
		return nil, nil // empty disjunction = false

	case notExpr:
		return expandDNF(n.child, !negated, limit)

	case andExpr:
		if negated {
			// De Morgan: NOT (A AND B) == (NOT A) OR (NOT B)
			return expandOr(n.children, true, limit)
		}
		return expandAnd(n.children, false, limit)

	case orExpr:
		if negated {
			// De Morgan: NOT (A OR B) == (NOT A) AND (NOT B)
			return expandAnd(n.children, true, limit)
		}
		return expandOr(n.children, false, limit)

	case eqExpr:
		if n.field == "" {
			return nil, fmt.Errorf("%w: empty field name", ErrInvalidPredicate)
		}
		if util.NilInterface(n.values) {
			return nil, fmt.Errorf("%w: %w: field %q has empty value set", ErrInvalidPredicate, core.ErrEmptyConstraint, n.field)
		}
		rv := reflect.ValueOf(n.values)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map:
			if rv.Len() == 0 {
				return nil, fmt.Errorf("%w: %w: field %q has empty value set", ErrInvalidPredicate, core.ErrEmptyConstraint, n.field)
			}
		}
		incl := n.incl
		if negated {
			incl = !incl
		}
		return []clause{{{field: n.field, isRange: false, incl: incl, values: n.values}}}, nil

	case rangeExpr:
		if n.field == "" {
			return nil, fmt.Errorf("%w: empty field name", ErrInvalidPredicate)
		}
		lo, hi, empty, err := rangeBounds(n)
		if err != nil {
			return nil, err
		}
		incl := n.incl
		if negated {
			incl = !incl
		}
		if empty {
			if incl {
				return nil, nil // include empty set -> false
			}
			return []clause{{}}, nil // exclude empty set -> true (wildcard)
		}
		return []clause{{{field: n.field, isRange: true, incl: incl, lo: lo, hi: hi}}}, nil

	default:
		return nil, fmt.Errorf("%w: unknown expr type %T", ErrInvalidPredicate, e)
	}
}

func rangeBounds(r rangeExpr) (lo, hi int64, empty bool, err error) {
	switch r.op {
	case core.ValueOpGT:
		if r.lo == math.MaxInt64 {
			return 0, 0, true, nil
		}
		return r.lo + 1, math.MaxInt64, false, nil
	case core.ValueOpGTE:
		return r.lo, math.MaxInt64, false, nil
	case core.ValueOpLT:
		if r.hi == math.MinInt64 {
			return 0, 0, true, nil
		}
		return math.MinInt64, r.hi - 1, false, nil
	case core.ValueOpLTE:
		return math.MinInt64, r.hi, false, nil
	case core.ValueOpBetween:
		if r.lo > r.hi {
			return 0, 0, false, fmt.Errorf("%w: between bounds out of order [%d,%d]", ErrInvalidPredicate, r.lo, r.hi)
		}
		return r.lo, r.hi, false, nil
	default:
		return 0, 0, false, fmt.Errorf("%w: unsupported range op %d", ErrInvalidPredicate, r.op)
	}
}

func expandOr(children []Expr, negated bool, limit int) ([]clause, error) {
	var out []clause
	for _, ch := range children {
		sub, err := expandDNF(ch, negated, limit)
		if err != nil {
			return nil, err
		}
		if len(out)+len(sub) > limit {
			return nil, fmt.Errorf("%w: > %d", ErrClauseExplosion, limit)
		}
		out = append(out, sub...)
	}
	return out, nil
}

func expandAnd(children []Expr, negated bool, limit int) ([]clause, error) {
	acc := []clause{{}} // identity for AND is True (one empty clause)
	for _, ch := range children {
		sub, err := expandDNF(ch, negated, limit)
		if err != nil {
			return nil, err
		}
		if len(sub) == 0 {
			return nil, nil // short-circuit False
		}
		next := make([]clause, 0, min(len(acc)*len(sub), limit))
		for _, a := range acc {
			for _, b := range sub {
				if len(next) >= limit {
					return nil, fmt.Errorf("%w: > %d", ErrClauseExplosion, limit)
				}
				merged := make(clause, 0, len(a)+len(b))
				merged = append(merged, a...)
				merged = append(merged, b...)
				next = append(next, merged)
			}
		}
		acc = next
	}
	return acc, nil
}

// buildNormalizedConjunction merges same-field include ranges (intersecting
// [lo1,hi1] ∩ [lo2,hi2]), prunes contradictory clauses, and enforces at most
// one non-range Include per field.
func buildNormalizedConjunction(cl clause) (*core.Conjunction, bool, error) {
	type rangeAccum struct {
		has    bool
		lo, hi int64
	}
	incRanges := map[core.FieldName]rangeAccum{}
	incEqSeen := map[core.FieldName]bool{}

	conj := core.NewConjunction()

	for _, lit := range cl {
		if lit.isRange && lit.incl {
			if incEqSeen[lit.field] {
				return nil, false, fmt.Errorf("%w: field %q combines equality and range include in one conjunction", ErrInvalidPredicate, lit.field)
			}
			cur := incRanges[lit.field]
			if !cur.has {
				incRanges[lit.field] = rangeAccum{has: true, lo: lit.lo, hi: lit.hi}
			} else {
				lo := max(cur.lo, lit.lo)
				hi := min(cur.hi, lit.hi)
				if lo > hi {
					return nil, false, nil // empty intersection -> unsatisfiable clause
				}
				incRanges[lit.field] = rangeAccum{has: true, lo: lo, hi: hi}
			}
			continue
		}
		if lit.isRange && !lit.incl {
			conj.NotBetween(lit.field, lit.lo, lit.hi)
			continue
		}
		if lit.incl {
			if incRanges[lit.field].has {
				return nil, false, fmt.Errorf("%w: field %q combines equality and range include in one conjunction", ErrInvalidPredicate, lit.field)
			}
			if incEqSeen[lit.field] {
				return nil, false, fmt.Errorf("%w: field %q has multiple equality includes in one conjunction; combine values into In(field, values)", ErrInvalidPredicate, lit.field)
			}
			incEqSeen[lit.field] = true
			conj.Include(lit.field, lit.values)
		} else {
			conj.Exclude(lit.field, lit.values)
		}
	}

	for field, r := range incRanges {
		if r.has {
			conj.Between(field, r.lo, r.hi)
		}
	}
	return conj, true, nil
}
