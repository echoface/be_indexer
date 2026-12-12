// Package scoreprune defines the sealed internal contract between collectors
// and engines for certified EntryID-level score pruning.
package scoreprune

// Seal prevents packages outside this module from implementing Competitive.
type Seal struct{}

// Competitive may skip an EntryID interval before Boolean evaluation.
// NextCompetitiveCandidate must return a target >= entry (as uint64 EntryID)
// and certify that no document in [entry, target) can improve the result.
type Competitive interface {
	NextCompetitiveCandidate(_ Seal, entry uint64) uint64
}
