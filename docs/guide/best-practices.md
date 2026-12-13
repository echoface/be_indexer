# be_indexer 使用指南与最佳实践

本文档面向**使用方（业务接入方）**，回答两个问题：怎么用对（语义正确）、怎么用稳（生产可用）。内部实现细节请参考 [ARCHITECTURE.md](../architecture/overview.md)，最小可运行代码请参考 [QUICK_START.md](quick-start.md) 与 [EXAMPLES.md](examples.md)。

## 目录

1. [选型](#1-选型)
2. [规则建模](#2-规则建模)
3. [Schema 与容器选型](#3-schema-与容器选型)
4. [全量构建](#4-全量构建)
5. [增量构建](#5-增量构建)
6. [快照发布](#6-快照发布)
7. [加载与热更新](#7-加载与热更新)
8. [在线查询](#8-在线查询)
9. [容量与性能](#9-容量与性能)
10. [全量/增量重建与 GC 调度（调用方自定策略）](#10-全量增量重建与-gc-调度调用方自定策略)
11. [可观测性与验证](#11-可观测性与验证)
12. [反模式](#12-反模式)

---

## 1. 选型

`be_indexer` 是**离线和在线分离**的库：离线把布尔规则编译成不可变的 Segment 文件，在线只读查询。先确认你的场景属于哪一类。

| 场景 | 推荐路径 | 关键 API |
|:-----|:---------|:---------|
| 规则量小、可接受停机重建、单进程嵌入 | 单段/多段直连 | `BuildSegment` / `BuildSegments` → `NewSegmentReader` / `OpenSegmentFile` → `NewEngine` |
| 生产在线服务、需要不停机更新、多版本规则 | Full + Delta + Publish + Holder | `NewFullIndexBuilder` / `NewDeltaIndexBuilder` → `Publish` / `Rollback` → `NewIndexHolder` |

只要满足下面任意一条，就应该走第二条路径：

- 每天有规则增删改，且不能接受“重建期间不可用”；
- 规则集大到无法整体物化在内存里（需要流式外部排序）；
- 需要回滚：保留多代 manifest，`CURRENT` 指回旧代即完成回滚。

生产环境请只通过 `loader`（`OpenIndex` / `NewIndexHolder`）加载：它会校验 manifest、schema hash、文件大小与整文件 SHA-256，再建立 mmap。直接调用 `segment` 属于高级用法。

---

## 2. 规则建模

这是最容易出线上事故的部分，务必先理解语义再写规则。

### 2.1 DNF 语义

- 一个 `Document` = 一条业务规则，内部多个 `Conjunction` 之间是 **OR**。
- 一个 `Conjunction` 内的多个字段之间是 **AND**。
- **K = 该 Conjunction 中 Include 字段的个数。** 命中要求这 K 个字段在本次 `Assignments` 里全部被满足。

```go
// 规则：18 <= age <= 25 AND city = "beijing"
doc := be_indexer.NewDocument(1).AddConjunction(
    be_indexer.NewConjunction().Between("age", 18, 25).
        In("city", "beijing"),
)
// K = 2：查询必须同时提供 age 和 city，否则该 Conjunction 不可能命中
```

**关键结论：查询缺少某个 Include 字段时，需要该字段的 Conjunction 一定不命中。** 这不是 bug，而是 K-Groups 的设计。业务上要保证 assignment 字段齐全，或把“字段缺失”显式建模成另一个 Conjunction。

### 2.2 同一字段在一个 Conjunction 内最多一个 Include

构建期会直接拒绝（`builder/normalize.go`），因为同字段多个 Include 会让“AND 语义”与倒排 OR 归并产生歧义。

```go
// 错误：同一字段两个 Include
conj.In("city", "bj").
     In("city", "sh")

// 正确：多个等值放进一个 Constraint（取值之间是 OR）
conj.In("city", "bj", "sh")

// 错误：同字段区间叠加
conj.GreaterThan("age", 18).LessThan("age", 35)

// 正确：合并为一个闭区间
conj.Between("age", 19, 34) // 整数上的 age > 18 AND age < 35
```

- **空约束都会在构建/`ExplainDocument`/`expr.Compile` 时返回 `ErrEmptyConstraint`**：包含空切片、`""`/非法 UTF-8 的 `ac_matcher` 模式串（无论是 `Include` 还是 `Exclude`）。如果某条规则需要“无某字段限制”，请直接省略该字段，不要塞入空列表。

同一字段可以有多个 Exclude（任意命中即 veto）。

### 2.3 Exclude 的语义与 Z-Entry

- `Exclude`（`NotIn`）**只在 assignment 显式命中被排除值时否决**。查询没有提供该字段时，没有对应游标，Exclude 不生效——它不能表达“字段缺失即不匹配”。
- **K=0 的 Conjunction 总会产生 wildcard 候选，但命中的 Exclude 仍会否决它。** 空 `NewConjunction()` 才是无条件规则；只带 Exclude 的 Conjunction 也是 K=0。

```go
// 全局兜底规则：除 city 命中 "rural" 外一律命中
global := be_indexer.NewDocument(2).AddConjunction(
    be_indexer.NewConjunction().NotIn("city", "rural"),
)

// 无条件命中的默认规则
fallback := be_indexer.NewDocument(3).AddConjunction(be_indexer.NewConjunction())
```

### 2.4 硬限制

| 项 | 限制 | 说明 |
|:---|:-----|:-----|
| `DocID` | `[-(2^43-1), 2^43-1]` | int64 编码进 64 位 ID，不可超范围 |
| 单文档 Conjunction 数 | < 256 | 超过构建报错 |
| K（单 Conjunction Include 数） | < 256 | 超过构建报错 |
| DocID 唯一性 | 全量构建内必须唯一 | 重复 DocID 会让不同文档的谓词合并成幻觉 Conjunction |

### 2.5 DocID 与 Version 的业务映射

- `DocID` 是规则的主键，由业务 ID 稳定映射得到，**更新用同 DocID + 新 Version，不要换新 DocID**；删除用 Delete tombstone。
- `Mutation.Version` 应在同 DocID 上单调递增；若同批 delta 内出现相同 `Version`，**按到达顺序后到者胜**（适合 `Version=0` 的流式推送）。

---

## 3. Schema 与容器选型

`FieldOption` 是两个**正交轴**：

- `IndexType`：用哪种倒排容器存 posting（决定“term 怎么找到 posting list”）。
- `Encoder`：字段值如何被 tokenize 成 term（决定“业务值变成什么 key”）。

| 业务需求 | `IndexType` | `Encoder` |
|:---------|:------------|:----------|
| 精确等值 / IN / NOT IN，词表 ≤ ~1M | `default`（或空） | `default`（字符串）/ `number`（整型） |
| 超大高熵 key（设备号、UUID、hash），从不需要枚举 | `mph_dict` | `default` / `number` |
| 超大且带前后缀结构的 key（URL、路径） | `fst_dict` | `default` |
| 在一段文本里筛多个关键词 | `ac_matcher` | `ac_matcher` |
| 数值区间（`>`、`<`、`Between`） | `ext_range` | `ext_range` |
| 经纬度半径覆盖 | `default` | `proximitygeo`（内置 [`container/geo`](../../container/geo/encoder.go)） |

选择要点：

- 没有明确理由时用 `default`：无外部依赖、可枚举、缓存友好。
- `mph_dict` / `fst_dict` / `proximitygeo` 依赖包级 `init()` 注册，使用时需要 side-effect import 对应内置容器/编码器包，否则构造 engine 时会报“unknown index kind” / “unknown container”。自定义容器与 `ExplainDocument` 扩展契约见 [扩展指南](extensions.md)。
- **Schema 是索引身份的一部分（`schemaHash`）。** 改字段名、`IndexType`、`Encoder` 都必须重新全量构建；delta 只能追加在同一 schema 下，否则 `OpenIndex` 会以 schema hash mismatch 拒绝加载。

```go
fields := be_indexer.Schema{
    "city":    {IndexType: be_indexer.IndexNameDefault, Encoder: "default"},
    "age":     {IndexType: be_indexer.IndexNameExtendRange, Encoder: be_indexer.IndexNameExtendRange},
    "keyword": {IndexType: be_indexer.IndexNameACMatcher, Encoder: be_indexer.IndexNameACMatcher},
}
```

---

## 4. 全量构建

全量构建负责“当前完整规则集”的一个不可变代（generation）。它采用流式输入与外部排序，降低语料整体物化的成本；内存并非严格有界，仍取决于热点 key、DocID 去重集合、最终字典以及 range 构建的区间数据。

```go
import "github.com/echoface/be_indexer/v2/builder"

b, err := be_indexer.NewFullIndexBuilder(be_indexer.FullIndexBuildOptions{
    Root:              "/data/index",
    Generation:        20240701,
    SnapshotWatermark: 100,          // full 包含的数据截止位置，也是累计 delta 的起点
    Fields:            fields,
    Options: be_indexer.BuildDirectoryOptions{
        MaxDocsPerSegment:          5_000_000, // 建议单段 ≤ 500 万文档
        MaxDistinctKeysInMemory:    2_000_000, // 每字段 collector 的 distinct key 溢写阈值
        MaxWildcardEntriesInMemory: 1_000_000, // K=0 条目溢写阈值
    },
    FailMode: builder.FailFast,       // 默认：任何文档级错误即失败
})
if err != nil {
    return err // 目标代已存在 (builder.ErrGenerationExists) 或配置错误
}
defer b.Close() // Build 前 abort+清理 tmp，Build 成功后是 no-op

for _, doc := range docs {
    if err := b.AddDocument(doc); err != nil {
        // FailFast 下 builder 已被 poison，后续 Add/Build 都会被拒绝
        return err
    }
}
fullDesc, err := b.Build() // 成功边界 = tmp 目录原子 rename 到最终代目录
```

实践建议：

- **`FailMode` 默认用 `builder.FailFast`**：少一条规则就意味着线上结果错误，宁可不发布。只有在明确接受“跳过坏规则”时才用 `builder.FailSkip`，并通过 `OnSkip func(docID, err)` 落审计日志。
- 文档级错误（校验/编码/重复 DocID）可被 `builder.FailSkip` 跳过；**builder 级错误（磁盘、溢写、rename）永远 fail fast**，无法跳过。
- `MaxDocsPerSegment` 越小，构建峰值内存越低、mmap 粒度越细，但段数增多会增加串行游标归并开销；500 万仅是起始调参建议，应按实际数据验证。
- `MaxDistinctKeysInMemory` 限制的是 **distinct key 数**，不是 posting 数；热点 key 仍会占内存。上线前用真实 key 分布压测峰值。
- `IgnoreUnindexedFields` 默认 false：规则里出现 schema 外字段直接失败。这是安全默认值，不要为了“能跑”轻易打开。
- 同一 `Root` 下同名代目录不可覆盖（`builder.ErrGenerationExists`），世代不可变；用新的 `Generation`。

---

## 5. 增量构建

Delta 表示一个时间窗口内的变更集合，最终查询语义是：

```text
Result = (FullResult - ChangedDocs) ∪ (DeltaResults - DeletedDocs)
```

**业务推荐一个 full + 一个累计 delta**，两者均可包含多个 segment。假设 full 包含截至位置 100 的数据，第一轮 delta 覆盖 `(100, 110]`；下一轮应构建覆盖 `(100, 120]` 的累计 delta 并替换上一轮。只用 `(110, 120]` 替换旧 delta 会丢失前一轮变更，也不满足 Manifest 的连续性校验。业务需保留 full 之后的完整变更，或维护每个 DocID 的最新变更状态（包括删除），作为累计 delta 的构建输入。

```go
import "github.com/echoface/be_indexer/v2/builder"

d, err := be_indexer.NewDeltaIndexBuilder(be_indexer.DeltaIndexBuildOptions{
    Root:                   "/data/index",
    Generation:             202407010001,
    FromWatermarkExclusive: 100,
    ToWatermarkInclusive:   110,
    Fields:                 fields,
    MaxChangedDocs:         1_000_000, // 限制去重后的变更 DocID 数，超过返回 ErrTooManyChangedDocs
    FailMode:               be_indexer.FailFast,
})
if err != nil { return err }
defer d.Close()

_ = d.AddMutation(be_indexer.Mutation{
    DocID: 7, Version: 3, Op: be_indexer.MutationUpsert, Document: doc,
})
_ = d.AddMutation(be_indexer.Mutation{
    DocID: 8, Version: 4, Op: be_indexer.MutationDelete,
})
deltaDesc, err := d.Build() // 空 delta 合法，会产出空的 changed/deleted sidecar
```

实践建议：

- **`DeltaIndexBuilder` 在 `AddMutation` 阶段原地按 `DocID` 压缩**（被覆盖的旧文档可立即被 GC），并立即完成校验和试编码、`FailSkip` 跳过记录不会误删批内已有合法版本。设置 `MaxChangedDocs` 上限（超限返回 `ErrTooManyChangedDocs`），通过定期全量重建控制累计 delta 规模。
- `Version` 单调递增；同版本时后到达的突变胜出；`upsert` 覆盖旧版本，`delete` 生成 tombstone，`delete` 后再 `upsert` 等于“重建”。
- 底层支持一个 Manifest 引用多个连续 delta，loader 用后续 delta 的 `changed_docs` 屏蔽旧版本；业务推荐在发布前整理为一个累计 delta，控制查询和版本管理成本。
- Delta 与 Full 必须使用同一份 `Fields`。

---

## 6. 快照发布、回滚与垃圾回收

发布是把 full 和 delta 的描述符组合成不可变快照，并在 `PUBLISH.lock` 互斥保护下校验构件完整性、写入 `manifests/manifest-XXXXXX.json` 并原子更新 `CURRENT`。推荐每个快照引用一个 full 和一个累计 delta；尚无增量时可以只引用 full。

```go
// 写入 manifests/manifest-202407010001.json，校验所有构件并原子切换 CURRENT
m, err := be_indexer.Publish("/data/index", be_indexer.PublishRequest{
    IndexName:  "targeting",
    Generation: 202407010001,
    Fields:     fields,
    Full:       fullDesc,
    Deltas:     []be_indexer.DeltaIndexDescriptor{deltaDesc},
})
if err != nil { return err }

// 若新代出现业务异常，可原子回滚到历史仍完整的 generation
_, err = be_indexer.Rollback("/data/index", 202407010000)

// 定期回收无引用过期产物（fail-closed：遇损坏 manifest 报错中止，跳过持 .build.lock 的活跃构建）
_, err = be_indexer.CollectGarbage("/data/index", be_indexer.GCOptions{
    KeepManifests: 3,
})
```

必须遵守的约束：

- **watermark 必须连续**：`Full.SnapshotWatermark → delta[0].From → delta[0].To → delta[1].From → …`，`Manifest.Validate` 会强制校验，不允许断档。
- **同名 manifest 不可覆盖**（返回 `ErrManifestExists`）；`Publish`、`Rollback`、`CollectGarbage` 均通过 `PUBLISH.lock` 互斥，活跃构建持有 `.build.lock` 避免在途构建被误删。
- 若使用进阶 `builder.NewSnapshotManifest` / `manifest.PublishManifest`，须自行负责构件校验顺序与 `Manifest.Validate`；常规业务统一使用 `be_indexer.Publish`。
- 回滚 = `be_indexer.Rollback(root, prevGeneration)`，内部确认历史 manifest 与其 full/delta 构件完整后再原子切换 `CURRENT`。

---

## 7. 加载与热更新

### 7.1 加载模式

```go
opts := be_indexer.LoaderOptions{SegmentLoad: be_indexer.SegmentLoadMmapVerify}
```

| 模式 | 行为 | 适用 |
|:-----|:-----|:-----|
| `SegmentLoadHeapVerify` | 读入堆 + 校验尺寸与整文件 SHA-256 | 单测、小规模验证 |
| `SegmentLoadMmapVerify` | 校验尺寸与整文件 SHA-256 后 mmap | **生产默认** |
| `SegmentLoadMmapTrustPublished` | 跳过整文件哈希，仍校验尺寸、段结构、版本、schema hash、block 边界与 checksum 元数据 | 仅当发布链已做可信校验、冷启动速度优先 |

### 7.2 常驻 Holder 与热更新

```go
holder, err := be_indexer.NewIndexHolder("/data/index", fields,
    be_indexer.LoaderOptions{SegmentLoad: be_indexer.SegmentLoadMmapVerify})
if err != nil { return err }
defer holder.Close()

// 收到 manifest 更新通知后
if err := holder.Reload(); err != nil {
    // 加载失败保持旧快照继续服务，记录告警即可
}

res, err := holder.Retrieve(be_indexer.Assignments{"age": []int{20}})
```

- 每进程持有一个 `Holder` 单例即可；引擎与快照不可变，`Retrieve` 并发安全。
- `Reload` 先完整加载并校验新快照，成功后才发布；失败时旧快照继续服务。`CURRENT` 未变化时 `Reload` 是 no-op，不会重复 mmap；遇到并发 GC 窗口 `ENOENT` 时自动重读一次 `CURRENT` 重试。
- 旧快照按引用计数回收：`Reload` 后仍在执行的查询会继续持有旧 mmap，最后一个查询结束后才 unmap。
- 不要跨 `Reload` 持有 `UnsafeCurrent()` 返回的引擎（仅供诊断）；查询请走 `Retrieve` / `RetrieveWithCollector`。
- 进程退出调用 `holder.Close()`（关闭后返回 `ErrHolderClosed`）；若直接使用 `SegmentReader` 或 `Engine`，必须在所有并发查询结束后显式调用 `Close()`（库不依赖 GC finalizer）。

---

## 8. 在线查询

### 8.1 Assignments 的形态

`Assignments = map[FieldName]Values`，`Values` 是 `any`，取值需与字段 `Encoder` 匹配：

```go
queries := be_indexer.Assignments{
    "age":     []int{20},                 // number encoder 接受 int/int64/[]int/[]int64...
    "city":    []string{"beijing"},       // default 接受 string/[]string
    "keyword": "I love go",               // ac_matcher 接受一段文本
}
res, err := engine.Retrieve(queries)
```

可直接传原生切片或标量值（从 JSON 解析 `Assignments` 时务必使用 `json.Decoder.UseNumber()`，避免 64 位整数经 `float64` 丢失超过 `2^53-1` 的精度）。同一个字段沿用同一 Encoder 语义，不要混用类型。

### 8.2 未知字段与错误处理

- **不在 schema 里的查询字段会被静默忽略**，这不会报错。业务侧应在查询入口按 schema 白名单过滤，避免上游字段名拼错导致“静默漏召回”。
- **查询默认 fail-fast**：已知字段赋值编码失败（如把 `"abc"` 传给 number encoder、超过 `2^53-1` 的 JSON `float64`、非法经纬度）或容器 `MatchQuery` 出错会立即返回错误，避免违约放行 `Exclude` 或掩盖数据/配置 Bug。
- 仅当明确接受“跳过脏赋值字段”并已确认不会放行关键 `Exclude` 约束时，才显式传入 `WithSkipInvalidFields()`，配合同时实现 `RetrieveObserver` 与 `FieldErrorObserver` 的 observer 记录 `OnFieldError`（容器 `MatchQuery` 错误在任何模式下都不会跳过）。

```go
// 如需显式跳过坏请求字段（风险：会绕过该字段的 Exclude 约束）：
res, err := engine.Retrieve(queries,
    be_indexer.WithSkipInvalidFields(),
    be_indexer.WithObserver(myFieldErrObserver),
)
```

### 8.3 结果与内存复用

- `Retrieve` 返回 `*BitmapDocSet`，是拷贝，可安全持有；用 `Cardinality()` / `Contains()` / `ForEach()` 访问。
- 高频路径用 `RetrieveWithCollector` 复用调用方拥有的 collector，减少分配；每个并发查询独占一个实例：

```go
collector := be_indexer.NewDocIDCollector() // 每个 worker 创建一次
collector.Reset() // 每次查询前重置
if err := engine.RetrieveWithCollector(queries, collector); err != nil { return err }
collector.Bitmap().ForEach(func(id be_indexer.DocID) { /* ... */ })
```

- `Bitmap()` 是借用视图，与 collector 共享存储，Reset/后续查询会修改它。需要长期持有时调用 `collector.Bitmap().Clone()`。
- 普通自定义 collector 每次查询收到唯一、可见的 DocID，顺序未指定。`CollectStop` 会停止整个 full/delta 查询；返回 error 时 collector 可能含部分结果。
- 只有能自行处理重复且不额外消耗配额的 collector 才应返回 `AcceptsDuplicates() == true`。Top-K 分数剪枝能力由内部 `internal/scoreprune` 契约提供，业务如需排名检索直接使用 `NewTopKCollector` 与 `NewScoreTable` / `RetrieveTopK`。

### 8.4 并发

引擎与快照不可变，`Retrieve` 可被高并发调用；`Holder` 负责 reload 期间的引用计数。**Builder 不是并发安全的**：`AddDocument` / `AddMutation` 必须串行调用。

---

## 9. 容量与性能

| 维度 | 建议 |
|:-----|:-----|
| 单段文档数 | ≤ 500 万（`MaxDocsPerSegment`） |
| 构建内存 | 用 `MaxDistinctKeysInMemory` + `MaxWildcardEntriesInMemory` 控制溢写；注意阈值按 distinct key 计，热点 key 仍占内存 |
| 查询路径分配 | 复用 `ResultCollector`；避免在热路径拼装额外结构 |
| 冷启动延迟 | mmap 首次查询触发缺页，发布后建议预热查询，避免尾部延迟抖动 |
| 并发度 | 单次查询串行组合各段游标，full/delta 也依次执行；通过并发查询利用多核，增加段数不会自动并行 |

关于 mmap 的零拷贝边界：在 little-endian 主机且输入对齐时，posting 数据与部分索引块借用 mmap；big-endian 或非对齐输入会显式解码，但 FlatDict 的词条元数据、Range/AC 的部分结构会在打开时解码到堆内存。也就是说“posting zero-copy”成立，“整个 SegmentReader zero-copy”不成立。真实内存占用请以压测为准，不要只按文件大小估算。

---

## 10. 全量/增量重建与 GC 调度（调用方自定策略）

基础库本身**不替业务制定阈值或调度策略**，而是通过无阈值的事实接口 `Manifest.Stats()`（返回 `ManifestStats`）以及 `Holder.Manifest()` / `Holder.Generation()` 暴露当前线上代统计数据，由调用方结合自己的 QPS、P99 监控和构建SLA 决定何时合入 delta 或触发全量重建。

```go
func maybeScheduleRebuild(holder *be_indexer.IndexHolder, root string, fullBuiltAt time.Time) {
	stats := holder.Manifest().Stats()

	// 示例策略（阈值完全由业务自己按 SLA 设定，不是库内置约束）：
	needFull := time.Since(fullBuiltAt) > 24*time.Hour ||
		stats.DeltaBytes > stats.FullBytes/4 ||
		(stats.ChangedDocs > 0 && float64(stats.DeletedDocs)/float64(stats.ChangedDocs) > 0.25)
	if needFull {
		// 1. 从权威数据源按统一 watermark 用 NewFullIndexBuilder 构建新 full
		// 2. 用 NewDeltaIndexBuilder 补齐构建窗口内的最新变更
		// 3. be_indexer.Publish(root, ...) 原子切换并通知线上 holder.Reload()
		// 4. be_indexer.CollectGarbage(root, be_indexer.GCOptions{KeepManifests: 3})
		return
	}

	if stats.DeltaSegmentCount > 16 {
		// 将自 Full 截止 watermark 起的累计 Mutation 重建为紧凑的单份 delta 再 Publish 替换旧 delta
	}
}
```

- **合并/重建 delta**：取得当前 full 截止 watermark 之后的累计 Mutation，交给 `NewDeltaIndexBuilder`；构建器在内存中按 `DocID` 压缩并生成紧凑 segment 与 `changed_docs.bin`/`deleted_docs.bin` sidecar。
- **全量重建**：从权威数据源取得确定 watermark 的全部有效规则交给 `NewFullIndexBuilder`；再用紧随该 watermark 的累计 delta 覆盖构建窗口变更后一起 `Publish`。
- **定期 GC**：所有发布任务统一走 `Publish` / `Rollback`，后台定期执行 `CollectGarbage` 清理未引用旧代（持 `.build.lock` 的活跃构建不会被误删）。

---

## 11. 可观测性与验证

### 11.1 查询指标

```go
res, err := engine.Retrieve(queries, be_indexer.WithObserver(myObserver))
```

`RetrieveObserver` 提供 `OnRetrieveStart` / `OnRetrieveEnd` / `OnConjunctionMatch` / `OnExcludeSkip` / `OnCursorInit`；配合 `WithSkipInvalidFields()` 使用时，实现 `core.FieldErrorObserver` 还能收到 `OnFieldError`。建议至少采集：命中数、耗时、跳过错误字段数、exclude skip 次数。

### 11.2 发布前校验

- 构建描述符是自描述的：可用 `manifest.SHA256File` 逐段核对 `desc.Size` / `desc.Checksum`（见 `examples/push_builder`）。
- 冷启动加载会校验 schema hash；schema 变更后旧 delta 一定加载失败，这是有意设计。

### 11.3 上线验证

- 核心检索相关改动必须做 shadow testing：用 `BooleanEngine` 的检索结果与原始规则逐条求值结果对比随机查询，保证 100% 一致。
- 推荐先离线跑“同数据双写对比”（新旧实现各查一批随机 assignment，比对 DocID 集合），再灰度切换。

---

## 12. 反模式

- 用一个进程级长期持有的 `Engine` 而不走 `Holder`，导致无法热更新、旧 mmap 无法及时回收；或在仍有并发查询时提前 `Close()` `SegmentReader`/`Engine`。
- 用大 delta 代替全量重建：delta 在内存维持 `latest` 映射，且 `MaxChangedDocs` 本就是为了拦住这种用法。
- 用“换新 DocID”表达更新，或混用超过 `2^53-1` 的 JSON float64 整数（未用 `UseNumber()`）。
- 手工修改线上 `CURRENT` 或跨代拼装未校验构件，而不使用 `Publish` / `Rollback`。
- 给规则写入空切片/`""` AC 模式（会触发 `ErrEmptyConstraint`），或同一字段在一个 Conjunction 里写两个 Include，或指望 Exclude 处理“字段缺失”。
- 生产环境为了冷启动速度使用 `SegmentLoadMmapTrustPublished`，但发布链并没有可信校验。
- 查询字段名拼错后依赖报错——未知字段会被静默忽略，必须在入口做 schema 白名单校验。
- 在热路径重复分配 collector 或拼接大量临时结构，抵消零拷贝收益。
- schema 改了却沿用旧 delta，或试图复用旧 full。

---

## 参考

- [QUICK_START.md](quick-start.md) — 端到端最小示例
- [EXAMPLES.md](examples.md) — 常见场景配方
- [ARCHITECTURE.md](../architecture/overview.md) — 分层设计、ID 编码、检索算法
- [API_REFERENCE.md](api-reference.md) — 包级 API 参考
- [indexes/README.md](../architecture/indexes/README.md) — 各索引容器选型与复杂度
- [../../examples/push_builder/main.go](../../examples/push_builder/main.go) — full + delta + publish + load 的可运行端到端示例
