package segment

import "github.com/echoface/be_indexer/core"

func (sr *SegmentReader) getPostingsByTerm(field core.FieldName, term string) (core.PostingIterator, error) {
	iters, err := sr.indexQuery(field, core.IndexNameDefault, core.StringQueryKey(term))
	if err != nil {
		return nil, err
	}
	if len(iters) == 0 {
		return nil, nil
	}
	return iters[0], nil
}

func (sr *SegmentReader) indexQuery(field core.FieldName, kind string, query core.QueryKey) ([]core.PostingIterator, error) {
	resolved, ok := sr.ResolveField(field)
	if !ok {
		return nil, core.ErrUnknownQueryField
	}
	return resolved.MatchQuery(kind, query)
}

func (sr *SegmentReader) multiPatternSearch(field core.FieldName, text string) ([]core.PostingIterator, error) {
	return sr.indexQuery(field, BlockKindAC, core.StringQueryKey(text))
}

func (sr *SegmentReader) getRangePostings(field core.FieldName, point int64) ([]core.PostingIterator, error) {
	return sr.indexQuery(field, BlockKindRange, core.Int64QueryKey(point))
}
