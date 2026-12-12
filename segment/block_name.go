// Package segment provides a zero-copy implementation of segment storage.
// It writes and reads memory-mappable binary files for the Boolean Expression Index.
package segment

import "strconv"

// blockKey builds an unambiguous length-prefixed MetaBlock.BlockIndex map key
// for a (field, kind) pair so field names containing "_" (e.g. "tag_mph") can
// never collide with another field's container block (e.g. "tag" + "mph_dict").
func blockKey(field, kind string) string {
	return strconv.Itoa(len(field)) + ":" + field + "/" + kind
}

func dictBlockName(field string) string            { return blockKey(field, BlockKindDict) }
func plBlockName(field string) string              { return blockKey(field, BlockKindPostings) }
func containerBlockName(field, kind string) string { return blockKey(field, kind) }
