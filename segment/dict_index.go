package segment

import (
	"fmt"

	"github.com/echoface/be_indexer/v2/core"
)

// DictIndex is the default IndexReader for fields backed by FlatDict + FlatPostingList.
type DictIndex struct {
	dict *FlatDict
}

// NewDictReader creates a DictIndex backed by the given FlatDict.
func NewDictReader(dict *FlatDict) DictIndex {
	return DictIndex{dict: dict}
}

func (c DictIndex) Validate(ctx BlockContext) error {
	if c.dict == nil {
		return nil
	}
	for _, item := range c.dict.items {
		if err := ValidatePostingRef(ctx.PostingBlock, PostingRef{Offset: item.postingOff, Count: item.postingCount}); err != nil {
			return err
		}
	}
	return nil
}

func (c DictIndex) MatchQuery(ctx *BlockContext, field core.FieldName, query core.QueryKey) error {
	if query.Kind != core.QueryKeyString {
		return fmt.Errorf("dict index: query must be string, got %T", query.Value())
	}
	if c.dict == nil {
		return nil
	}
	ref, found := c.dict.FindString(query.Str)
	if !found {
		return nil
	}
	if err := ctx.EmitPostingRef(ref); err != nil {
		return fmt.Errorf("field %s: %w", field, err)
	}
	return nil
}

func init() {
	RegisterIndex(core.IndexNameDefault, IndexDef{
		Reader: func(b []byte) (IndexReader, error) {
			dict, err := NewFlatDict(b)
			if err != nil {
				return nil, err
			}
			return NewDictReader(dict), nil
		},
		Builder: func(env BuilderEnv) IndexBuilder { return NewDictBuilder(env) },
		Match:   ExactTermMatcher,
	})
}

// DictBuilder implements IndexBuilder for the default term-posting path.
type DictBuilder struct {
	merger *SortedPostingMerger
}

func NewDictBuilder(env BuilderEnv) IndexBuilder {
	return &DictBuilder{
		merger: NewSortedPostingMergerFromEnv(env),
	}
}

func (b *DictBuilder) AddRecord(record any, entries []core.EntryID) error {
	term, ok := record.(string)
	if !ok {
		return fmt.Errorf("DictBuilder: expected string record, got %T", record)
	}
	return b.merger.Add([]byte(term), entries)
}

func (b *DictBuilder) Build(bw BlockWriter) error {
	dict := map[string]PostingRef{}
	n, err := b.merger.WritePostings(bw, func(key []byte, ref PostingRef) error {
		dict[string(key)] = ref
		return nil
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	dictBytes, err := EncodeFlatDict(dict)
	if err != nil {
		return err
	}
	return bw.WriteBlock(BlockKindDict, dictBytes)
}
