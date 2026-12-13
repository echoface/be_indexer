package segment

import (
	"fmt"

	"github.com/echoface/be_indexer/v2/core"
)

// MagicNumber identifies the Segment v6 binary format.
// v6 places biasedDocID above conjIndex in EntryID, uses zero-copy aligned
// FlatDict and RangeIndex (BEIRNG3 with 64-bit offsets), and supports additive
// schema evolution via MetaBlock.Fields.
var MagicNumber = []byte("BEIDX\x00\x00\x06")

const (
	SegmentVersionV6 = 6

	wildcardsBlockName = "__wildcards"
	checksumPrefix     = "sha256:"
)

// Block kind discriminators stored in BlockDef.Kind.
const (
	BlockKindPostings  = "postings"
	BlockKindDict      = "dict"
	BlockKindAC        = "ac_matcher"
	BlockKindRange     = "ext_range"
	BlockKindWildcards = "wildcards"
)

// MetaBlock defines the immutable segment footer metadata. Data blocks are
// stored before the JSON footer; the final 8 bytes of the segment point to this
// metadata block.
type MetaBlock struct {
	Version        int                 `json:"version"`
	DocCount       int                 `json:"doc_count"`
	SchemaHash     string              `json:"schema_hash,omitempty"`
	Fields         []FieldMetadata     `json:"fields"`
	BlockIndex     map[string]BlockDef `json:"block_index"`
	WildcardsBlock string              `json:"wildcards_block,omitempty"`
}

// FieldMetadata records a field's name, container, and encoder in the segment footer.
type FieldMetadata struct {
	Name      string `json:"name"`
	IndexType string `json:"index_type"`
	Encoder   string `json:"encoder"`
}

func schemaFromFieldDumps(fields []FieldMetadata) (core.Schema, error) {
	schema := make(core.Schema, len(fields))
	for _, field := range fields {
		name := core.FieldName(field.Name)
		if _, exists := schema[name]; exists {
			return nil, fmt.Errorf("duplicate field %s", name)
		}
		schema[name] = core.FieldOption{
			IndexType: field.IndexType,
			Encoder:   field.Encoder,
		}
	}
	return schema, nil
}

func schemaHashFromFieldDumps(fields []FieldMetadata) (string, error) {
	schema, err := schemaFromFieldDumps(fields)
	if err != nil {
		return "", err
	}
	return core.ComputeSchemaHash(schema)
}

// BlockDef describes one data block. Field/Kind are the structured identity
// (Field is empty for the wildcards block), Offset/Size locate it, and
// Checksum (sha256:...) protects its bytes.
type BlockDef struct {
	Field    string `json:"field,omitempty"`
	Kind     string `json:"kind"`
	Offset   uint64 `json:"offset"`
	Size     uint64 `json:"size"`
	Checksum string `json:"checksum,omitempty"`
}
