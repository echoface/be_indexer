package be_indexer

import "github.com/echoface/be_indexer/v2/core"

type (
	DocID       = core.DocID
	DocIDList   = core.DocIDList
	FieldName   = core.FieldName
	Values      = core.Values
	ValueOp     = core.ValueOp
	Assignments = core.Assignments
	Document    = core.Document
	Conjunction = core.Conjunction
	Predicate   = core.Predicate
	Constraint  = core.Constraint
	FieldOption = core.FieldOption
	Schema      = core.Schema
)

const (
	MaxDocID             = core.MaxDocID
	ValueOpEQ            = core.ValueOpEQ
	ValueOpGT            = core.ValueOpGT
	ValueOpLT            = core.ValueOpLT
	ValueOpBetween       = core.ValueOpBetween
	ValueOpGTE           = core.ValueOpGTE
	ValueOpLTE           = core.ValueOpLTE
	IndexNameDefault     = core.IndexNameDefault
	IndexNameACMatcher   = core.IndexNameACMatcher
	IndexNameExtendRange = core.IndexNameExtendRange
)

// NewDocument creates an empty DNF document.
func NewDocument(id DocID) *Document { return core.NewDocument(id) }

// NewConjunction creates an empty AND clause.
func NewConjunction() *Conjunction { return core.NewConjunction() }
