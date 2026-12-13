package builder

import (
	"fmt"
	"sort"

	"github.com/echoface/be_indexer/v2/core"
)

// MutationOp describes the final operation for a changed document.
type MutationOp uint8

const (
	MutationUpsert MutationOp = iota + 1
	MutationDelete
)

// Mutation is an input event for delta index construction.
// For equal Version values (e.g. Version == 0), later arrivals win.
type Mutation struct {
	DocID    core.DocID
	Version  uint64
	Op       MutationOp
	Document *core.Document
}

// DeltaPlan is the normalized latest-state view used to build a delta index.
type DeltaPlan struct {
	Documents   []*core.Document
	ChangedDocs []core.DocID
	DeletedDocs []core.DocID
}

// validateMutation checks a single mutation's structural validity. It is the
// per-mutation (isolatable) validation used both by DeltaIndexBuilder.AddMutation
// (enqueue-time, subject to FailMode) and by BuildDeltaPlan (defensive).
func validateMutation(mutation Mutation) error {
	if !core.ValidDocID(mutation.DocID) {
		return fmt.Errorf("invalid mutation doc id %d", mutation.DocID)
	}
	if mutation.Op != MutationUpsert && mutation.Op != MutationDelete {
		return fmt.Errorf("invalid mutation op %d for doc %d", mutation.Op, mutation.DocID)
	}
	if mutation.Op == MutationUpsert {
		if mutation.Document == nil {
			return fmt.Errorf("upsert mutation for doc %d requires document", mutation.DocID)
		}
		if mutation.Document.ID != mutation.DocID {
			return fmt.Errorf("upsert mutation doc id mismatch: event=%d document=%d", mutation.DocID, mutation.Document.ID)
		}
	}
	return nil
}

// BuildDeltaPlan compacts mutations by DocID and keeps the highest version
// (tie-breaking equal versions by arrival order, last-write-wins). Caller-owned
// *core.Document values are never mutated.
func BuildDeltaPlan(mutations []Mutation) (*DeltaPlan, error) {
	capHint := len(mutations)
	if capHint > 65536 {
		capHint = 65536
	}
	latest := make(map[core.DocID]Mutation, capHint)
	for _, mutation := range mutations {
		if err := validateMutation(mutation); err != nil {
			return nil, err
		}
		prev, ok := latest[mutation.DocID]
		if !ok || mutation.Version >= prev.Version {
			if mutation.Op != MutationUpsert {
				mutation.Document = nil
			}
			latest[mutation.DocID] = mutation
		}
	}
	return buildDeltaPlanFromMap(latest), nil
}

func buildDeltaPlanFromMap(latest map[core.DocID]Mutation) *DeltaPlan {
	changed := make([]core.DocID, 0, len(latest))
	for id := range latest {
		changed = append(changed, id)
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i] < changed[j] })

	plan := &DeltaPlan{ChangedDocs: changed}
	for _, id := range changed {
		mutation := latest[id]
		switch mutation.Op {
		case MutationUpsert:
			docCopy := *mutation.Document
			docCopy.Version = mutation.Version
			plan.Documents = append(plan.Documents, &docCopy)
		case MutationDelete:
			plan.DeletedDocs = append(plan.DeletedDocs, id)
		}
	}
	return plan
}
