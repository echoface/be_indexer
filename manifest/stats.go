package manifest

// ManifestStats aggregates factual counts and sizes across a Manifest's full
// and delta descriptors without encoding any compaction policy or thresholds.
type ManifestStats struct {
	Generation     uint64 `json:"generation"`
	FullGeneration uint64 `json:"full_generation"`
	FullDocCount   uint64 `json:"full_doc_count"`
	FullSegments   int    `json:"full_segments"`
	FullBytes      uint64 `json:"full_bytes"`

	DeltaCount      int    `json:"delta_count"`
	DeltaSegments   int    `json:"delta_segments"`
	DeltaDocCount   uint64 `json:"delta_doc_count"`
	DeltaBytes      uint64 `json:"delta_bytes"`
	ChangedDocCount uint64 `json:"changed_doc_count"`
	DeletedDocCount uint64 `json:"deleted_doc_count"`
}

// Stats computes factual counts and sizes across the manifest's full and delta descriptors.
func (m Manifest) Stats() ManifestStats {
	s := ManifestStats{
		Generation:     m.Generation,
		FullGeneration: m.Full.Generation,
		FullSegments:   len(m.Full.Segments),
		DeltaCount:     len(m.Deltas),
	}
	for _, seg := range m.Full.Segments {
		s.FullDocCount += seg.DocCount
		s.FullBytes += seg.Size
	}
	for _, d := range m.Deltas {
		s.DeltaSegments += len(d.Segments)
		for _, seg := range d.Segments {
			s.DeltaDocCount += seg.DocCount
			s.DeltaBytes += seg.Size
		}
		s.ChangedDocCount += d.ChangedDocCount
		s.DeletedDocCount += d.DeletedDocCount
	}
	return s
}
