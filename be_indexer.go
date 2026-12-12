// Package be_indexer builds and queries immutable Boolean Expression indexes.
// Documents are DNF rules (or compiled from ASTs via package expr). BuildSegment
// compiles them into Segment v6 bytes; NewEngine serves a fixed segment set with
// additive schema evolution, and NewIndexHolder loads atomically published
// full+delta snapshots with safe concurrent reloads and full-index reuse.
//
// The root package is the minimal application-facing API (L1), organized by
// document, query, score, build, segment, and snapshot management (Publish,
// Rollback, CollectGarbage, and factual Manifest.Stats). Advanced container
// extensions use core, parser, and segment directly; custom policy scheduling
// lives in the caller using factual ManifestStats.
//
// Posting data uses zero-copy views on aligned little-endian hosts. Complete
// queries may allocate for encoding, cursors and owned results. Reuse collectors
// to reduce allocation; collectors are local to one retrieval goroutine.
package be_indexer
