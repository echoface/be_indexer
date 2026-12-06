package core

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"sort"
)

const schemaHashDomain = "be_indexer/schema/v1"

// NormalizeFieldOption returns the canonical indexing configuration for a field.
func NormalizeFieldOption(field FieldName, option FieldOption) (FieldOption, error) {
	if field == "" {
		return FieldOption{}, fmt.Errorf("field name is required")
	}
	normalized := option
	if normalized.IndexType == "" {
		normalized.IndexType = IndexNameDefault
	}
	// Preserve the current runtime semantics: an omitted encoder means the
	// default exact-term encoder, independently of IndexType.
	if normalized.Encoder == "" {
		normalized.Encoder = IndexNameDefault
	}
	return normalized, nil
}

type SchemaField struct {
	Field  FieldName
	Option FieldOption
}

// NormalizeSchema validates and returns fields in deterministic name order.
func NormalizeSchema(schema Schema) ([]SchemaField, error) {
	if len(schema) == 0 {
		return nil, fmt.Errorf("fields are required")
	}
	normalized := make([]SchemaField, 0, len(schema))
	for field, option := range schema {
		canonical, err := NormalizeFieldOption(field, option)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, SchemaField{Field: field, Option: canonical})
	}
	sort.Slice(normalized, func(i, j int) bool {
		return normalized[i].Field < normalized[j].Field
	})
	return normalized, nil
}

// ComputeSchemaHash returns a deterministic fingerprint for canonical field
// semantics. Map order and explicit-vs-default option spelling do not affect
// the result; changing a field name, index type, or encoder does.
func ComputeSchemaHash(schema Schema) (string, error) {
	normalized, err := NormalizeSchema(schema)
	if err != nil {
		return "", err
	}
	return computeNormalizedSchemaHash(normalized), nil
}

// ValidateSchemaCompatible checks additive schema evolution compatibility:
// every field present in artifactSchema (a built segment or manifest) must exist
// in runtimeSchema with identical canonical (IndexType, Encoder).
// runtimeSchema may declare additional fields not yet present in artifactSchema;
// those fields simply produce no postings when querying the older artifact.
func ValidateSchemaCompatible(artifactSchema, runtimeSchema Schema) error {
	artFields, err := NormalizeSchema(artifactSchema)
	if err != nil {
		return fmt.Errorf("artifact schema invalid: %w", err)
	}
	rtFields, err := NormalizeSchema(runtimeSchema)
	if err != nil {
		return fmt.Errorf("runtime schema invalid: %w", err)
	}
	rtMap := make(map[FieldName]FieldOption, len(rtFields))
	for _, f := range rtFields {
		rtMap[f.Field] = f.Option
	}
	for _, af := range artFields {
		rtOpt, ok := rtMap[af.Field]
		if !ok {
			return fmt.Errorf("schema incompatible: runtime schema missing artifact field %q", af.Field)
		}
		if rtOpt != af.Option {
			return fmt.Errorf("schema incompatible: field %q option mismatch: artifact=%+v runtime=%+v", af.Field, af.Option, rtOpt)
		}
	}
	return nil
}

func computeNormalizedSchemaHash(normalized []SchemaField) string {
	h := sha256.New()
	writeSchemaHashString(h, schemaHashDomain)
	var count [4]byte
	binary.LittleEndian.PutUint32(count[:], uint32(len(normalized)))
	_, _ = h.Write(count[:])
	for _, field := range normalized {
		writeSchemaHashString(h, field.Field)
		writeSchemaHashString(h, field.Option.IndexType)
		writeSchemaHashString(h, field.Option.Encoder)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func writeSchemaHashString(h hash.Hash, value string) {
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}
