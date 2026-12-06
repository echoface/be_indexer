package be_indexer

import (
	"time"

	"github.com/echoface/be_indexer/manifest"
)

var emptyDocIDsSidecarChecksum = manifest.SHA256Checksum(manifest.EncodeDocIDs(nil))

// IndexMaintenanceDecision 是供业务参考的索引合并或全量重建建议。
// 本文件只做统计和阈值评估；数据读取、构建、发布和 Reload 由业务安排。
// 业务推荐使用一个 full 和一个累计 delta，每个索引均可包含多个 segment。
type IndexMaintenanceDecision string

const (
	IndexMaintenanceDecisionNone         IndexMaintenanceDecision = "none"
	IndexMaintenanceDecisionRebuildDelta IndexMaintenanceDecision = "minor"
	IndexMaintenanceDecisionRebuildFull  IndexMaintenanceDecision = "major"
)

// IndexMaintenanceStats 保存 Manifest 中的静态统计，供业务评估索引合并或重建。
type IndexMaintenanceStats struct {
	Generation     uint64
	FullGeneration uint64
	FullDocCount   uint64
	FullSegments   int
	FullBytes      uint64

	DeltaCount    int
	DeltaSegments int
	DeltaDocCount uint64
	DeltaBytes    uint64

	ChangedDocCount uint64
	DeletedDocCount uint64

	DeltaDocsRatio        float64 // DeltaDocCount / FullDocCount
	DeltaBytesRatio       float64 // DeltaBytes / FullBytes
	ChangedDocsRatio      float64 // ChangedDocCount / FullDocCount
	DeletedDocsRatio      float64 // DeletedDocCount / FullDocCount (用于 MajorTombstoneRatio 判定)
	DeletedToChangedRatio float64 // DeletedDocCount / ChangedDocCount (仅观测参考)

	// ChangeCountsAvailable 表示未发现缺失的变更/删除计数，不表示跨 delta 去重。
	ChangeCountsAvailable bool `json:"HasExactChangeCounts"`
}

// IndexMaintenancePolicy 定义评估阈值，仅实际值严格大于阈值时触发。
type IndexMaintenancePolicy struct {
	MinorDeltaSegmentThreshold int
	MinorDeltaDocsRatio        float64
	MinorDeltaBytesRatio       float64
	MinorChangedDocsRatio      float64
	MinorP99Ratio              float64

	MajorChangedDocsRatio float64
	MajorDeltaBytesRatio  float64
	// MajorTombstoneRatio 对应 DeletedDocsRatio (DeletedDocCount / FullDocCount)，
	// 衡量全量索引中已失效文档占比，避免小规模 delta 中单次删除误触发全量重建。
	MajorTombstoneRatio float64
	// MajorFullAge 是距当前 full 构建完成的时长阈值；<= 0 时不评估此项。
	MajorFullAge time.Duration
}

type IndexMaintenanceRuntimeObservation struct {
	FullOnlyP99        time.Duration
	FullDeltaP99       time.Duration
	TimeSinceFullBuild time.Duration `json:"FullAge"`
}

type IndexMaintenanceOptions struct {
	Policy      IndexMaintenancePolicy
	Observation IndexMaintenanceRuntimeObservation
}

type IndexMaintenanceReason struct {
	Code      string
	Value     float64
	Threshold float64
}

type IndexMaintenanceRecommendation struct {
	Decision IndexMaintenanceDecision
	Stats    IndexMaintenanceStats
	Reasons  []IndexMaintenanceReason
}

func DefaultIndexMaintenancePolicy() IndexMaintenancePolicy {
	return IndexMaintenancePolicy{
		MinorDeltaSegmentThreshold: 16,
		MinorDeltaDocsRatio:        0.05,
		MinorDeltaBytesRatio:       0.10,
		MinorChangedDocsRatio:      0.05,
		MinorP99Ratio:              1.20,

		MajorChangedDocsRatio: 0.20,
		MajorDeltaBytesRatio:  0.30,
		MajorTombstoneRatio:   0.20,
		MajorFullAge:          48 * time.Hour,
	}
}

func CollectIndexMaintenanceStats(m Manifest) IndexMaintenanceStats {
	s := IndexMaintenanceStats{Generation: m.Generation, FullGeneration: m.Full.Generation}
	s.FullSegments = len(m.Full.Segments)
	for _, seg := range m.Full.Segments {
		s.FullDocCount += seg.DocCount
		s.FullBytes += seg.Size
	}

	s.DeltaCount = len(m.Deltas)
	s.ChangeCountsAvailable = true
	for _, delta := range m.Deltas {
		s.DeltaSegments += len(delta.Segments)
		for _, seg := range delta.Segments {
			s.DeltaDocCount += seg.DocCount
			s.DeltaBytes += seg.Size
		}
		s.ChangedDocCount += delta.ChangedDocCount
		s.DeletedDocCount += delta.DeletedDocCount

		// Empty deltas written by DeltaIndexBuilder carry emptyDocIDsSidecarChecksum;
		// their zero counts are exact, not missing.
		changedIsKnownEmpty := delta.ChangedDocsChecksum == emptyDocIDsSidecarChecksum
		deletedIsKnownEmpty := delta.DeletedDocsChecksum == emptyDocIDsSidecarChecksum
		if delta.ChangedDocsFile != "" && delta.ChangedDocCount == 0 && !changedIsKnownEmpty {
			s.ChangeCountsAvailable = false
		}
		if delta.DeletedDocsFile != "" && delta.DeletedDocCount == 0 && delta.ChangedDocCount == 0 && !deletedIsKnownEmpty {
			s.ChangeCountsAvailable = false
		}
	}
	s.DeltaDocsRatio = compactRatio(s.DeltaDocCount, s.FullDocCount)
	s.DeltaBytesRatio = compactRatio(s.DeltaBytes, s.FullBytes)
	s.ChangedDocsRatio = compactRatio(s.ChangedDocCount, s.FullDocCount)
	s.DeletedDocsRatio = compactRatio(s.DeletedDocCount, s.FullDocCount)
	s.DeletedToChangedRatio = compactRatio(s.DeletedDocCount, s.ChangedDocCount)
	return s
}

func EvaluateIndexMaintenance(m Manifest, opts IndexMaintenanceOptions) IndexMaintenanceRecommendation {
	return EvaluateIndexMaintenanceStats(CollectIndexMaintenanceStats(m), opts)
}

func EvaluateIndexMaintenanceStats(stats IndexMaintenanceStats, opts IndexMaintenanceOptions) IndexMaintenanceRecommendation {
	policy := opts.Policy
	if policy == (IndexMaintenancePolicy{}) {
		policy = DefaultIndexMaintenancePolicy()
	}
	majorReasons := majorCompactReasons(stats, policy, opts.Observation)
	if len(majorReasons) > 0 {
		return IndexMaintenanceRecommendation{Decision: IndexMaintenanceDecisionRebuildFull, Stats: stats, Reasons: majorReasons}
	}
	minorReasons := minorCompactReasons(stats, policy, opts.Observation)
	if len(minorReasons) > 0 {
		return IndexMaintenanceRecommendation{Decision: IndexMaintenanceDecisionRebuildDelta, Stats: stats, Reasons: minorReasons}
	}
	return IndexMaintenanceRecommendation{Decision: IndexMaintenanceDecisionNone, Stats: stats}
}

func majorCompactReasons(stats IndexMaintenanceStats, policy IndexMaintenancePolicy, obs IndexMaintenanceRuntimeObservation) []IndexMaintenanceReason {
	var reasons []IndexMaintenanceReason
	if stats.ChangeCountsAvailable && stats.ChangedDocsRatio > policy.MajorChangedDocsRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "major_changed_docs_ratio", Value: stats.ChangedDocsRatio, Threshold: policy.MajorChangedDocsRatio})
	}
	if stats.DeltaBytesRatio > policy.MajorDeltaBytesRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "major_delta_bytes_ratio", Value: stats.DeltaBytesRatio, Threshold: policy.MajorDeltaBytesRatio})
	}
	if stats.ChangeCountsAvailable && stats.DeletedDocsRatio > policy.MajorTombstoneRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "major_tombstone_ratio", Value: stats.DeletedDocsRatio, Threshold: policy.MajorTombstoneRatio})
	}
	if policy.MajorFullAge > 0 && obs.TimeSinceFullBuild > policy.MajorFullAge {
		reasons = append(reasons, IndexMaintenanceReason{Code: "major_full_age", Value: float64(obs.TimeSinceFullBuild), Threshold: float64(policy.MajorFullAge)})
	}
	return reasons
}

func minorCompactReasons(stats IndexMaintenanceStats, policy IndexMaintenancePolicy, obs IndexMaintenanceRuntimeObservation) []IndexMaintenanceReason {
	var reasons []IndexMaintenanceReason
	if stats.DeltaSegments > policy.MinorDeltaSegmentThreshold {
		reasons = append(reasons, IndexMaintenanceReason{Code: "minor_delta_segments", Value: float64(stats.DeltaSegments), Threshold: float64(policy.MinorDeltaSegmentThreshold)})
	}
	if stats.DeltaDocsRatio > policy.MinorDeltaDocsRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "minor_delta_docs_ratio", Value: stats.DeltaDocsRatio, Threshold: policy.MinorDeltaDocsRatio})
	}
	if stats.DeltaBytesRatio > policy.MinorDeltaBytesRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "minor_delta_bytes_ratio", Value: stats.DeltaBytesRatio, Threshold: policy.MinorDeltaBytesRatio})
	}
	if stats.ChangeCountsAvailable && stats.ChangedDocsRatio > policy.MinorChangedDocsRatio {
		reasons = append(reasons, IndexMaintenanceReason{Code: "minor_changed_docs_ratio", Value: stats.ChangedDocsRatio, Threshold: policy.MinorChangedDocsRatio})
	}
	if obs.FullOnlyP99 > 0 && obs.FullDeltaP99 > 0 && policy.MinorP99Ratio > 0 {
		p99Ratio := float64(obs.FullDeltaP99) / float64(obs.FullOnlyP99)
		if p99Ratio > policy.MinorP99Ratio {
			reasons = append(reasons, IndexMaintenanceReason{Code: "minor_p99_ratio", Value: p99Ratio, Threshold: policy.MinorP99Ratio})
		}
	}
	return reasons
}

func compactRatio(n, d uint64) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}
