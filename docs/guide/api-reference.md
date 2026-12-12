# be_indexer API 参考

业务接入优先使用最小稳定的根包 `github.com/echoface/be_indexer`（L1）；容器与存储扩展直接使用 `core`、`parser`、`segment`、`manifest`（L2）；`internal/*`（L3）仅供仓库内部使用，不承诺外部兼容性。完整声明以 `go doc github.com/echoface/be_indexer` 为准。

## API 分组

| 文件 | 主要 API |
|---|---|
| `api_document.go` | `Document`、`Conjunction`、`Predicate`、`Constraint`、`Schema`、`Assignments`、`NewDocument`、`NewConjunction` |
| `api_query.go` | `Engine`、`NewEngine`、`NewDocIDCollector`、`ResultCollector`、`QueryOption`、`ExplainDocument`、closed 错误（`ErrEngineClosed`/`ErrHolderClosed`） |
| `api_score.go` | `NewTopKCollector`、`ScoreSource`、`ScoreTable`、`NewScoreTable`、`ScoredDoc`、`MissingScoreMode` |
| `api_build.go` | `BuildSegment`、`BuildSegments`、`NewFullIndexBuilder`、`NewDeltaIndexBuilder`、`Mutation`、`ErrTooManyChangedDocs`、`ErrEmptyConstraint` |
| `api_segment.go` | `SegmentReader`、`NewSegmentReader`、`NewSegmentReaderWithOptions`、`OpenSegmentFile`、校验/编码选项、`ErrReaderClosed` |
| `api_snapshot.go` | `OpenIndex`、`NewIndexHolder`、`Publish`、`Rollback`、`CollectGarbage`、`Manifest`、`ManifestStats` |

库只提供构建、发布、回滚、GC、查询与诊断原语及 `Manifest.Stats()` / `Holder.Manifest()` / `Holder.Generation()` 事实信息；合并/全量重建时机与指标策略由调用方自行实现。

可执行示例见根目录 [example_test.go](../../example_test.go)，运行 `go test . -run Example`。

## 规则模型

- `Document` 是 DNF 规则；`Cons []*Conjunction` 之间为 OR，`ID` 是业务主键，`Version` 是业务版本。
- `Conjunction.Constraints` 为 `map[FieldName][]*Constraint`。字段间为 AND；同字段最多一个 Include，可有多个 Exclude。
- `NewConjunction().In(field, values...)` / `.Include(field, values...)` 添加等值 Include；`NotIn` / `Exclude` 添加 Exclude。`Between` 表示闭区间；`GreaterThan`、`LessThan` 是严格比较。**空约束与产生 0 条编码记录的约束（包括 `Include`/`Exclude` 空切片、`""` 或非法 UTF-8 的 AC 模式串）会被拒绝并返回 `ErrEmptyConstraint`。**
- `K` 是 Include Constraint 数。K=0 产生 wildcard 候选，但仍受 Exclude 和可见性过滤约束。
- `DocID` 范围为 `[-(2^43-1), 2^43-1]`；Conjunction 数和 K 均小于 256。全量 corpus 内 DocID 必须唯一。
- `Assignments` 是 `map[FieldName]Values`，其中 `Values` 为 `any`，值的形态由 Encoder 决定。

`Predicate` 由 `Field FieldName` 与匿名嵌入的 `Constraint` 组成。`Constraint` 包含 `Value`、`Operator ValueOp` 和 `Incl`。`ValueOpEQ` 表示等值或集合成员关系，`ValueOpGT/LT` 为严格比较，`ValueOpBetween` 为闭区间；具体可用运算符由字段编码器决定。`FieldName` 是 `string` 的别名。

`FieldCount()` 返回 `Constraints` 的字段键数量；`IncludeCount()` 返回其中含 Include 约束的字段数，合法规则中等于 K。例如 `city in ["bj", "sh"] AND city not in ["gz"] AND age > 18 AND device not in ["bot"]` 有 3 个字段、4 个约束，`FieldCount()` 为 3，`IncludeCount()` 为 2。值列表长度不增加 K。底层 `ConjID.IncludeCount()` 从 ID 位编码中读取相同的 K。

直接通过 `Conjunction` 的链式构造器组合成约束：

```go
conjunction := be_indexer.NewConjunction().
    GreaterThan("age", int64(18)).
    In("city", "bj", "sh")
```

（进阶场景若需直接构造 `core.Predicate` / `core.Constraint` 结构体，可直接使用字段字面量并由 `doc.AddConjunction(...)` 或 `builder` 归一化校验。）

规则序列化使用 `cons`、`predicates`、`inc`、`value`、`operator` 等 JSON 字段；`Conjunction.Constraints` 的 JSON 名为 `predicates`。

```go
fields := be_indexer.Schema{
    "city": {IndexType: be_indexer.IndexNameDefault},
    "age":  {IndexType: be_indexer.IndexNameExtendRange, Encoder: "ext_range"},
}
doc := be_indexer.NewDocument(1).AddConjunction(
    be_indexer.NewConjunction().Between("age", 18, 25).Include("city", "beijing"),
)
```

`FieldOption.IndexType` 选择物理容器，`Encoder` 选择值编码器。默认等值容器使用 FlatDict 二分查找。详见 [索引类型](../architecture/indexes/README.md)。

## 构建与资源所有权

```go
func BuildSegment(w io.Writer, fields Schema, docs []*Document, opts BuildSegmentOptions) error
func BuildSegments(newWriter func(int) (io.Writer, error), fields Schema,
    docs []*Document, opts BuildSegmentsOptions) (int, error)
func NewFullIndexBuilder(opts FullIndexBuildOptions) (*FullIndexBuilder, error)
func NewDeltaIndexBuilder(opts DeltaIndexBuildOptions) (*DeltaIndexBuilder, error)
```

`BuildSegments` 在创建 writer 前校验整个 corpus 的 DocID 唯一性。writer 由调用方管理，包括关闭及错误时删除未完成产物。流式 Full/Delta builder 构造成功后立即 `defer Close()`；构建期在 `tmp/building-*` 下持有 `.build.lock` 租约防止被 `CollectGarbage` 误删，`Build()` 时先清理 `.runs`/`.wildcard-runs`/`.build.lock`，并在 `PUBLISH.lock` 下将临时代目录原子 rename 为最终目录。

`DeltaIndexBuilder` 在 `AddMutation` 阶段按 `DocID` 原地去重压缩（超过 `MaxChangedDocs` 时返回 `ErrTooManyChangedDocs` 并将 builder 置为 poisoned），同时对 `MutationUpsert` 立即执行规范化与试编码并严格遵守 `FailMode`（`FailSkip` 触发 `OnSkip` 并跳过该突变，不会隐式删除或覆盖批内已有合法版本）；同 `Version` 时按到达顺序**后到者胜**；写入内部副本的 `Version` 不修改调用方传入的 `*Document`。

直接使用 `segment.NewSegmentBuilder` 时：

- `MaxDistinctKeysInMemory <= 0` 关闭溢写，忽略 `TmpDir`。
- 正阈值要求非空 `TmpDir`，其含义是调用方拥有的父目录。每个 builder 在其内创建私有子目录，只清理该子目录。
- `Write()` 成功或失败都会关闭 builder 并清理私有 run；放弃构建时调用 `Close()`。重复 Close 安全；关闭后 AddField/AddRecord/Write 返回 `segment.ErrBuilderClosed`。
- builder 不关闭传入的 writer。阈值按 distinct key 数计，不承诺严格的字节内存上限。

根包选项名统一为 `BuildSegmentOptions`、`BuildSegmentsOptions`、`FullIndexBuildOptions`、`DeltaIndexBuildOptions`。子包保留各自原生名称；根包不提供旧别名。

Full/Delta builder 的 `BuildDirectoryOptions.MaxDistinctKeysInMemory <= 0` 使用 `segment.DefaultMaxDistinctKeysInMemory`，默认值为 1,000,000。此阈值按每个字段 collector 的不同 key 数计算，同一热点 key 累积的 EntryID 仍消耗内存。

## 编码器与存储扩展

`parser.PredicateEncoder` 定义构建、查询之间的编码约定：

```go
type PredicateEncoder interface {
    EncodeConstraint(expr *core.Constraint) ([]parser.EncodedRecord, error)
    EncodeAssignment(value interface{}) ([]parser.EncodedQuery, error)
}
```

`EncodeConstraint` 把一个约束转换为一个或多个容器记录，例如 `city in ["bj", "sh"]` 产生两个 term 记录。构建器将 `EncodedRecord.Record` 与该约束的 EntryID 传给 `IndexBuilder.AddRecord`。`EncodeAssignment` 把查询中一个字段的值转换为容器查询参数，由 `IndexReader.MatchQuery` 返回倒排游标。编码器在 Schema 编译后复用，`EncodeAssignment` 必须支持并发调用。

`NumberTokenizer` 把数值或数值列表转换为精确十进制整数 term（仅接受精确十进制字符串、可选 `.0+` 后缀与精确可表示的整数/浮点数：`|float64| <= 2^53-1`、`float32` `<= 2^24-1`，拒绝静默截断、科学计数法及超限精度损失；从 JSON 反序列化 `Assignments` 时应使用 `json.Decoder.UseNumber()`）。数值区间使用 `RangeEncoder`；空间半径编码器内置于 [`container/geo`](../../container/geo/encoder.go)（`proximitygeo`）。

自定义容器/编码器扩展与 `ExplainDocument` 接入说明见 [扩展指南](extensions.md)、[`examples/custom_container`](../../examples/custom_container/example.go) 及 [`examples/extensions`](../../examples/extensions/main.go)；可通过 `parser.ExplainDetailFormatter` 扩展 `ExplainDocument` 明细文本，并通过 `segment.ValidatePostingRef` 简化跨块引用校验。

`segment.FieldMetadata` 是 segment footer 中的字段元数据；`BlockContext.PostingBlock` 是供容器定位 posting 的字节块。`EncodeFlatDict` 和 `EncodeFlatPostingList` 返回编码后的字节，写入目标由调用方负责。

## Reader 与校验

```go
func NewSegmentReader(data []byte) (*SegmentReader, error)
func NewSegmentReaderWithOptions(data []byte, opts SegmentReaderOptions) (*SegmentReader, error)
func OpenSegmentFile(path string, opts OpenSegmentFileOptions) (*SegmentReader, error)
```

`NewSegmentReader` 借用调用方字节切片；Reader 和查询游标存活期间不可修改。`OpenSegmentFile` 对同一文件句柄进行可选整文件校验后 mmap。Reader 采用纯显式生命周期（不使用 GC finalizer）：谁 Open 谁 Close；`NewEngine` 成功后接管传入 readers，构造失败时由调用方关闭它们。**`SegmentReader.Close()` 与 `Engine.Close()` 必须在所有并发检索完成后调用**；Close 幂等，关闭后调用读写/查询返回 `ErrReaderClosed` / `ErrEngineClosed`。

`BlockChecksumOnOpen` 是直接打开 Reader 的默认值；`BlockChecksumDisabled` 跳过 payload 哈希，但仍校验 checksum 元数据与结构。所有打开模式均强制校验块名与长度前缀 key（`<len(field)>:<field>/<kind>`）一致性、字段 IndexType 与 postings/index 块配对、字典偏移与词典序、posting 长度/count/padding/Block128 头、AC 结构与跨块引用、range 点表和树拓扑。结构检查不逐条扫描 EntryID，也不替第三方容器验证其私有格式。

所有文件整数使用 little-endian。对齐的 little-endian posting/AC 数组借用原始字节；big-endian 或非对齐输入显式解码。FlatDict、range 等部分元数据会分配 Go heap。

## 检索与 collector

```go
func NewEngine(fields Schema, readers []*SegmentReader) (*Engine, error)
// Engine、CompositeEngine、IndexHolder 均支持：
Retrieve(queries Assignments, opts ...QueryOption) (*BitmapDocSet, error)
RetrieveWithCollector(queries Assignments, collector ResultCollector, opts ...QueryOption) error
RetrieveTopK(queries Assignments, k int, scores ScoreSource, opts ...QueryOption) ([]ScoredDoc, error)
```

`Retrieve` 返回独立集合，可长期持有。`RetrieveWithCollector` 遵循以下契约：

```go
type ResultCollector interface {
    Add(DocID) CollectResult
}
type DuplicateTolerantCollector interface {
    ResultCollector
    AcceptsDuplicates() bool
}
```

普通 collector 每次查询只收到唯一、可见的 DocID；顺序未指定。显式接受重复的 collector 自行去重且不能让重复消耗额外配额，内置 bitmap/Top K 已实现该能力。分数竞争剪枝由内部 `internal/scoreprune` 契约控制，不暴露在 L1 公共接口。

`CollectStop` 终止整个查询，包括尚未执行的 full/delta 层。collector 由单个查询 goroutine 独占，调用方在复用前 Reset。error 返回时流式结果可能不完整，应丢弃或重置。

```go
collector := be_indexer.NewDocIDCollector() // worker 私有，可跨查询复用
collector.Reset()
err := engine.RetrieveWithCollector(assignments, collector)
if err != nil { return err }
result := collector.Bitmap() // 借用，后续 Reset/Add 会修改它
owned := result.Clone()       // 需要长期保留时复制
```

`NewScoreTable(ids, scores)`（接受严格递增有符号 `DocID` 与对应得分切片）返回可做块上界安全剪枝的 `ScoreTable`，内部与 `Engine.SetScoreSource` / `IndexHolder.SetScoreSource` 共享原子发布的不可变分数快照。`NewTopKCollector(k, nil)` 返回任意前 k 个不同命中；有分数时返回精确最佳 k 个，收满 k 后继续搜索。`RetrieveTopK(..., nil)` 使用已发布的分数快照；未发布时按零分和 signed DocID 排序，语义不同于无分数 collector。详见 [Top K 设计](../design/topk.md)。

查询错误处理默认为 **fail-fast**：已知字段的 `EncodeAssignment` 失败以及任何容器 `MatchQuery` / `MatchRecord` 错误（配置不匹配、块损坏等）都会立即终止查询并返回错误；未知字段始终忽略，缺字段/`nil`/空切片按标准缺失语义处理。仅当明确需要容忍脏请求载荷并自担风险时，才使用 `WithSkipInvalidFields()`（诊断对应 `WithExplainSkipInvalidFields(true)`）跳过 `EncodeAssignment` 失败的字段——该字段会按“缺失”处理（抑制 Include 并**绕过该字段 Exclude**），并在实现 `FieldErrorObserver` 时通过 `OnFieldError` 上报；容器 `MatchQuery` 错误永远不会跳过。`OnConjunctionMatch` 是各层的 Conjunction 诊断事件，不等于最终去重、合并后的结果数。

Engine 可并发查询；`SetDocVisibilityMask` 及其 mask 必须在发布引擎前配置完成，不可与查询并发修改。`SetScoreSource` 支持原子替换不可变分数快照。

`NewDocVisibilityMask()` 创建全部可见的过滤器；`Hide(docID)` 使该 ID 在使用此 mask 的引擎或 collector 中不可见，`IsVisible(docID)` 查询过滤状态。它不检查文档是否存在，也不修改索引文件。例如较新 delta 更新了 DocID=7，loader 会在较旧 delta 的 mask 中隐藏 7，使查询使用新版本。业务用 `OpenIndex`/`NewIndexHolder` 时由 loader 配置；手动组装引擎时由调用方配置。collector 的 `Reset()` 会清除 mask，复用时需在 Reset 后重新设置。

底层 `FieldCursor.Current()` 与 `PostingIterator.Current()` 都返回当前 EntryID，耗尽时返回 `EndEntryID`，可用 `IsEnd()` 判断。`EntryID.ConjID()` 读取所属子句 ID；`FieldCursors.RemoveExhausted()` 移除排序后末尾的耗尽游标，调用前必须完成排序。

## 快照、发布、回滚与 GC

生产发布、回滚与清理统一使用根包 L1 原子原语（全部通过 `PUBLISH.lock` 互斥序列化）：

```go
func Publish(root string, req PublishRequest) (Manifest, error)
func Rollback(root string, generation uint64) (Manifest, error)
func CollectGarbage(root string, opts GCOptions) (GCReport, error)
```

- `Publish` 在 `PUBLISH.lock` 内校验构件完整性、写入不可变 `manifests/manifest-XXXXXX.json` 并原子更新 `CURRENT`；若同名 `manifests/<name>` 已存在则返回 `ErrManifestExists`。
- `Rollback` 在 `PUBLISH.lock` 内校验目标 generation 的 manifest 及对应 full/delta 构件仍然完整后，将 `CURRENT` 原子切回该代。
- `CollectGarbage` fail-closed 读取 `manifests/` 与 `CURRENT`（遇到损坏 manifest 或非法 `CURRENT` 引用立即中止并返回错误，绝不静默跳过）；对仍在持有 `.build.lock` 的活跃 `tmp/building-*` 构建目录无条件跳过，其余孤立临时目录、旧 manifest 和过期无引用 generation 按 `KeepManifests`（默认 3）与 `MinAge`（默认 1h）清理。

生产加载优先用 `OpenIndex` 或 `NewIndexHolder`，自动核对 schema hash、manifest 与 sidecar。加载模式：

| 模式 | 行为 |
|---|---|
| `SegmentLoadHeapVerify` | 读入 heap，核对大小与整文件 SHA-256 |
| `SegmentLoadMmapVerify` | 默认；同一文件句柄校验大小和整文件 SHA-256 后 mmap |
| `SegmentLoadMmapTrustPublished` | 校验大小与结构，跳过 payload 哈希；仅用于已经可信验证的发布产物 |

`Holder.Reload` 仅在新快照全部加载成功后切换，失败保留旧快照；若读到 `CURRENT` 后、打开文件前恰遇后台 GC 清理导致 `ENOENT`，会自动重读一次 `CURRENT` 并重试。旧 mmap 等最后一个在途查询退出才回收；不要跨 Reload 使用 `UnsafeCurrent()` 的返回值；关闭后调用检索或 Reload 返回 `ErrHolderClosed`。通过 `holder.Manifest().Stats()`（返回 `ManifestStats`）与 `holder.Generation()` 可无阻塞获取当前运行代与事实统计，由业务侧决定何时触发全量或增量重建。

> [!NOTE]
> L2 高级子包 `engine.NewCompositeEngine`、`loader.LoadSnapshot` 与 `manifest` 手工原语（`WriteDocIDsSidecar`、`PublishManifest`、`PublishCurrent`）仍可用于进阶定制，使用前须自行遵守其构造不变量；普通接入统一走根包 `Publish` / `Rollback` / `CollectGarbage` / `OpenIndex` / `NewIndexHolder`。

## 性能口径

核心游标循环保持低开销；完整查询仍有编码、迭代器和结果所有权分配。普通 collector 的唯一性保证需要去重集合，内置可接受重复的 collector 避免额外集合。单次查询串行归并各段，Composite 依次执行各层；并行度来自多个查询。评估时同时观察吞吐、P99、分配、RSS、冷启动及构建峰值。
