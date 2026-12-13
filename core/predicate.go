package core

import (
	"fmt"

	"github.com/echoface/be_indexer/v2/internal/util"
)

type (
	// FieldName identifies a field in a rule, schema, or query assignment.
	FieldName = string

	// ValueOp specifies the value comparison within a Constraint.
	// Incl selects inclusion or exclusion of the resulting value set.
	ValueOp int

	Values interface{}

	// Constraint describes a value set and whether matching it includes or
	// excludes a candidate. It has no field name; Predicate binds it to a field.
	// The zero Operator is EQ. Supported operators depend on the field's encoder.
	Constraint struct {
		Incl     bool    `json:"inc"`                // include: true exclude: false
		Value    Values  `json:"value"`              // scalar or collection accepted by the encoder
		Operator ValueOp `json:"operator,omitempty"` // comparison operator; defaults to EQ
	}

	// Predicate is one logical condition: a field and its constraint,
	// such as age > 18 or city not in ["shanghai", "beijing"].
	Predicate struct {
		Constraint
		Field FieldName `json:"field"`
	}

	// Assignments supplies query-time values by field, e.g. {"age": 20}.
	Assignments map[FieldName]Values
)

const (
	// ValueOpEQ matches any supplied value (set membership for a collection).
	ValueOpEQ ValueOp = 0
	// ValueOpGT and ValueOpLT are strict integer comparisons in the range encoder.
	ValueOpGT ValueOp = 1
	ValueOpLT ValueOp = 2
	// ValueOpBetween describes a closed integer interval [lo, hi].
	ValueOpBetween ValueOp = 3
	// ValueOpGTE and ValueOpLTE are inclusive integer comparisons (>=, <=).
	ValueOpGTE ValueOp = 4
	ValueOpLTE ValueOp = 5
)

func (ass Assignments) Size() (size int) {
	for _, v := range ass {
		if util.NilInterface(v) {
			continue
		}
		size++
	}
	return size
}

func NewConstraint(op ValueOp, value Values, incl bool) Constraint {
	return Constraint{
		Operator: op,
		Incl:     incl,
		Value:    value,
	}
}

func (v *Constraint) BooleanToken() string {
	if v.Incl {
		return "in"
	}
	return "not"
}

func (v *Constraint) String() string {
	return fmt.Sprintf("%s %s%v", v.BooleanToken(), v.OperatorName(), v.Value)
}

func (v *Constraint) OperatorName() string {
	switch v.Operator {
	case ValueOpGT:
		return ">"
	case ValueOpLT:
		return "<"
	case ValueOpBetween:
		return "between"
	case ValueOpGTE:
		return ">="
	case ValueOpLTE:
		return "<="
	default:
		break
	}
	return ""
}
