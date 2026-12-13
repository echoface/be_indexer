package be_indexer

import (
	"github.com/echoface/be_indexer/v2/builder"
	"github.com/echoface/be_indexer/v2/engine"
	"github.com/echoface/be_indexer/v2/loader"
	"github.com/echoface/be_indexer/v2/manifest"
)

type (
	CompositeEngine      = engine.CompositeEngine
	IndexHolder          = loader.Holder
	LoaderOptions        = loader.Options
	SegmentLoadMode      = loader.SegmentLoadMode
	Manifest             = manifest.Manifest
	ManifestStats        = manifest.ManifestStats
	SegmentDescriptor    = manifest.SegmentDescriptor
	FullIndexDescriptor  = manifest.FullIndexDescriptor
	DeltaIndexDescriptor = manifest.DeltaIndexDescriptor
	PublishRequest       = builder.PublishRequest
	GCOptions            = manifest.GCOptions
	GCReport             = manifest.GCReport
)

const (
	FormatVersionSegmentV6        = manifest.FormatVersionSegmentV6
	SegmentLoadHeapVerify         = loader.SegmentLoadHeapVerify
	SegmentLoadMmapVerify         = loader.SegmentLoadMmapVerify
	SegmentLoadMmapTrustPublished = loader.SegmentLoadMmapTrustPublished
)

var ErrManifestExists = manifest.ErrManifestExists

// OpenIndex loads CURRENT into an owned full+delta engine. Close it after use.
func OpenIndex(root string, fields Schema, opts LoaderOptions) (*CompositeEngine, error) {
	return loader.OpenIndex(root, fields, opts)
}

// NewIndexHolder loads an index and manages concurrent queries and snapshot reloads.
func NewIndexHolder(root string, fields Schema, opts LoaderOptions) (*IndexHolder, error) {
	return loader.NewHolder(root, fields, opts)
}

// Publish builds and validates the generation manifest, verifies all referenced
// artifacts exist under root, creates manifests/manifest-XXXXXX.json, and
// atomically updates CURRENT under PUBLISH.lock.
func Publish(root string, req PublishRequest) (Manifest, error) {
	return builder.Publish(root, req)
}

// Rollback atomically switches CURRENT back to a previously published, still
// complete generation manifest under PUBLISH.lock.
func Rollback(root string, generation uint64) (Manifest, error) {
	return manifest.Rollback(root, generation)
}

// CollectGarbage safely removes unreferenced old manifests, full/delta generation
// directories, and aged orphaned tmp/building-* directories under root.
func CollectGarbage(root string, opts GCOptions) (GCReport, error) {
	return manifest.CollectGarbage(root, opts)
}
