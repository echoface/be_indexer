# ChangeLog

All notable changes to this project will be documented in this file.

## [v2.0.0] - Unreleased (Major Module Upgrade, L1 API Convergence & P0 Correctness Hardening)

### Breaking Changes & Migration Guide

模块正式升级为 `v2`（`github.com/echoface/be_indexer/v2`），根包（L1）收敛为面向业务的最小稳定契约，移除冗余构造器、内置策略与不安全调试入口，并分离扩展模板与外部 geo 依赖：

| 移除 / 调整的旧符号或路径 | 迁移目标 |
|---|---|
| 模块导入路径 `github.com/echoface/be_indexer` | 升级为 Go Module v2：`github.com/echoface/be_indexer/v2`（子包同步为 `github.com/echoface/be_indexer/v2/<pkg>`） |
| `api_maintenance.go`（`IndexMaintenance*`、`EvaluateIndexMaintenance*`、`DefaultIndexMaintenancePolicy`） | 库不再内置调度阈值策略；使用 `holder.Manifest().Stats()`（`ManifestStats`）与 `holder.Generation()` 在调用方自定调度 |
| `NewBlockMaxScoreTable` / `BlockMaxScoreTable` / `DenseScoreTable` / `RoaringScoreTable` / `Competitive*` | 统一使用 `be_indexer.NewScoreTable(ids, scores)`（`ScoreTable`、`ScoreSource`、`TopKCollector`）；竞争剪枝收敛至 `internal/scoreprune`；保留 `Engine.SetScoreSource` / `CompositeEngine.SetScoreSource` / `Holder.SetScoreSource` |
| `NewSnapshotManifest`、`PublishManifest`、`PublishCurrent`、`WriteDocIDsSidecar`（根包 L1） | 统一使用 `be_indexer.Publish(root, PublishRequest{...})` 与 `be_indexer.Rollback(root, gen)`；底层原语留在 L2 `manifest` / `builder` |
| `GCGenerations` | 重命名为 `be_indexer.CollectGarbage(root, GCOptions{...})`（内置 `PUBLISH.lock` 与 `.build.lock` 保护，fail-closed） |
| `LoadSnapshot`、`NewCompositeEngine`（根包 L1） | 业务统一走 `be_indexer.OpenIndex` / `be_indexer.NewIndexHolder`；手动构造接口留在 L2 `loader` / `engine` |
| `NewPredicate`、`NewPredicateWithConstraint`、`NewConstraint`、`NewIntValues`、`NewInt32Values`、`NewInt64Values`、`NewStrValues` | 直接使用 `Conjunction.Include` / `Exclude` / `In` / `NotIn` / `Between` / `GreaterThan` / `LessThan` 传入原生值或切片 |
| `DeltaIndexBuildOptions.MaxMutations` / `ErrTooManyMutations` | 重命名为 `MaxChangedDocs` / `ErrTooManyChangedDocs`（按去重后变更 DocID 计数） |
| `WithStrictQuery()` / `WithExplainStrictQuery(bool)` / 查询默认宽松容错 | **默认改为 fail-fast**：已知字段 `EncodeAssignment` 报错及任何容器 `MatchQuery`/`MatchRecord` 错误直接失败；如需对脏请求字段宽容跳过，改用 `WithSkipInvalidFields()` / `WithExplainSkipInvalidFields(true)`（仅限编码失败字段且会绕过该字段 `Exclude`，容器 `MatchQuery` 报错永不跳过） |
| `SegmentReader.GetPostingsByTerm` / `IndexQuery` / `MultiPatternSearch` / `GetRangePostings` | 调试裸视图接口不再导出；业务检索统一走 `Engine` / `IndexHolder` 与 `ExplainDocument` |
| `oracle.EvaluateDocument` / `MatchDocuments` / `EvaluateConjunction` | 迁移至 `internal/oracletest`（仅供测试）；在线诊断使用 `be_indexer.ExplainDocument` |
| `util` 包 | 迁移至 `internal/util`（非导出内部工具） |
| `container/example` | 迁移至 `examples/custom_container`（`package custom_container`，并示范 `IndexValidator` + `ExplainDetailFormatter` + `Block128`） |
| **内置扩展与 `ExplainDocument` 增强** | `container/geo` 保持内置于主模块并扩展多圆/多点查询、`nil` 处理与 `ExplainDetailFormatter`；新增 `parser.ExplainDetailFormatter`、`segment.ValidatePostingRef` 与 [examples/extensions](examples/extensions/main.go) / [docs/guide/extensions.md](docs/guide/extensions.md) |
| `parser.ValueTokenizer` / `RegisterValueTokenizer` / `NumberTokenizer` / `ExactTermEncoder` | 收敛为单一 `parser.PredicateEncoder` + `parser.RegisterPredicateEncoder` 契约；内置精确词项与整数编码器直接使用 `parser.DefaultEncoder` / `parser.NumberEncoder`（支持 `AssignmentAppender` 零分配快路径） |
| `builder.SnapshotManifestRequest` | 合并为 `builder.PublishRequest`，`builder.NewSnapshotManifest(req PublishRequest)` 直接复用 |
| `DocVisibilityMask` / `NewDocVisibilityMask` / `Engine.SetDocVisibilityMask` / `DocIDCollector.SetDocVisibilityMask` | 统一使用 `*BitmapDocSet` 与 `Engine.SetHiddenDocs(*BitmapDocSet)` |
| `core.DenseScoreTable` / `core.RoaringScoreTable`、`core.Term` / `WildcardTerm` / `WildcardFieldName`、`AddConjunctions` / `AddPredicateValues` / `NewPredicate*` / `NewIntValues*`、`SegmentBuilder.SetWildcardsBlockFile`、`FlatPostingList` 生产残留 | 清理历史死代码与冗余封装：统一 `core.ScoreTable`、`core.GallopEntryID`、`Conjunction.Include`/`Exclude` 与 `SegmentBuilder.SetWildcardsWriter` 直写流式归并（消除临时 wildcard sidecar 落盘与重复 SHA-256） |

### Fixed (P0 Correctness, Safety & Lifecycle)

- **P0-1 块名歧义校验与写/读双侧防御**：`MetaBlock.BlockIndex` 改用长度前缀编码 `<len(field)>:<field>/<kind>`，消除 `field="a"` + `a_mph` 等跨字段拼接碰撞；writer 重复关闭报错；`SegmentReader` 打开期校验块 key 与 `Field/Kind` 一致性及 postings/index 块完整性。
- **P0-2 移除 `SegmentReader` GC Finalizer 引发的 Use-After-Free**：彻底删除 `runtime.SetFinalizer`，改为纯显式 `Close()` 生命周期管理；关闭后操作返回 `ErrReaderClosed` / `ErrEngineClosed` / `ErrHolderClosed`。
- **P0-3 发布/回滚/GC/热更新竞态修复**：新增跨平台 `internal/filelock`（`.build.lock` 构建租约 + `PUBLISH.lock` 互斥锁）；`CollectGarbage` 对损坏 manifest / 无效 `CURRENT` 改为 fail-closed 中止并保护活跃 `.build.lock` 目录；`Publish` 在 `PUBLISH.lock` 内校验构件；`Holder.Reload` 在 `ENOENT` 窗口自动重读 `CURRENT` 重试一次。
- **P0-4 大整数解析禁止静默精度丢失**：`NumberTokenizer` 等整数解析移除 `ParseFloat` 宽容回退，严格校验精确十进制字符串（可选 `.0+` 后缀）及无损整数范围（`|float64| <= 2^53-1`、`float32` `<= 2^24-1`），拒绝科学计数法与超限精度截断。
- **P0-5 `DeltaIndexBuilder` 内存与 `FailSkip` 契约修复**：`AddMutation` 原地按 `DocID` 压缩 `latest` 映射并执行 `MaxChangedDocs` 上限检查；`MutationUpsert` 立即试编码并遵守 `FailMode`（`FailSkip`/`OnSkip` 不污染同批已有合法版本）；同版本突变按到达顺序后到者胜；浅拷贝避免改写调用方 `*Document`。
- **P0-7 禁止静默空约束与空/非法 AC 模式串**：`BuildSegment`、`DeltaIndexBuilder`、`expr.Compile`、`ExplainDocument` 与 `ACBuilder` 统一拒绝空约束及空/非法 UTF-8 模式串，返回 `ErrEmptyConstraint`。

## [Unreleased] - 2026-07-05

### Changed (Compact Index Architecture)

消除 K-Grouping 的物理分桶存储，EntryID 高位编码 K 达成自然排序分组：

- **K-Group Elimination**: segment 格式 v3→v4。blockKey 从 `(K<<16|fieldID)` 简化为 `fieldID`。所有 K 的 posting list 合并为每个 field 一份连续块，K 过滤下沉为查询时 `SubViewByK` 二分定位。
- **Compact Retrieve**: engine 检索从 `for k:=maxK; k>=0; k--` 外层循环 + `retrieveK()` 改为单次 `initCursors()` + `mergeCursors()`，K 从 EntryID 动态读取 (`conjID.Size()`)。
- **AllK Sentinel 移除**: segment 方法 `GetPostingsByTerm`/`GetRangePostings`/`MultiPatternSearch` 去掉 `k int` 参数，K 过滤职责归 engine。

### Added (Pluggable Container Extension)

容器型索引可以通过接口注册实现扩展，参考 Lucene PostingsFormat / RocksDB TableFactory 模式：

- `segment.ContainerReader` / `segment.ContainerBuilder` 接口 + `RegisterContainer()` 注册表
- 内置 `ac_matcher`（AC 自动机）、`ext_range`（段树）注册为 container
- `segment.SegmentReader.ContainerQuery()` 通用容器 dispatch
- `engine/boolean_engine.go` `default` 分支路由未知 `QueryKind` 到 `ContainerQuery`
- `parser.EncodedPosting.Value any` / `parser.EncodedQuery.Value any` 承载自定义容器数据
- `container/geo` 示例：基于 geohash 的空间索引容器（150 LOC 完整容器实现）
- `segment.NewPostingListAt` 导出，外部 ContainerReader 可零拷贝创建 posting view

### Removed

- 删除查询路径不再使用的 `FlatPostingList.SubView` / `SubViewByK`；K 由 `mergeCursors` 从 EntryID 动态读取。

- `SegmentReader.Contains()` (dead code, always returned true)
- `segment.AllK`
- `OnCursorInit(k int, ...)` → `OnCursorInit(fieldCount int)`
- `NewNumberParser2` (dead code)
- `NewPredicate2` → renamed to `NewPredicateWithExpr`
- `AddPredicate3` → renamed to `AddPredicateValues`

## [Unreleased] - 2026-04-17

### Changed (Major Architecture Refactoring)

完全重构了 `be_indexer` 的架构，从基于堆内存的索引结构升级为读写分离、零拷贝 (mmap) 的物理段架构。

**主要变更：**

1. **强类型的领域包划分**
   - 移除庞杂的根目录 API，拆分为 `core`、`builder`、`segment`、`engine` 四个核心包。
   - `builder`: 提供 `BuildSegmentFromDocs` 方法，将 DNF 规则文档编译为高度优化的物理段文件 (.seg)。
   - `segment`: 引入 `Builder` 进行位元对齐写入，引入 `MmapReader` 通过 `syscall.Mmap` 提供 Zero-Copy 的加载能力。
   - `engine`: 引入 `BooleanEngine`，基于抽象的 `FieldCursor` 执行 K-Groups 短路求交算法。

2. **零拷贝底层数据结构**
   - `FlatPostingList`: 原生的基于切片映射的变长倒排链。
   - `FlatDict`: 极度紧凑的字符串到 Offset 的扁平哈希字典。
   - `ACMatcher`: 将 Aho-Corasick 树扁平化为可直接映射的 Double-Array Trie (DAT)。

3. **极致的编码与短路求交算法**
   - 将 Size(K)、Index、DocID 压缩为 64-bit 的 `ConjID`。
   - 在 K-Groups 算法 ( `retrieveK` ) 中提供了针对 `NOT IN` (Exclude) 规则的原生 First-Class 支持 (Z-Entry 短路排异机制)。

4. **移除冗余与过时代码**
   - 彻底移除了 `roaringidx` 包（被基于 K 隔离的扁平结构取代）。
   - 移除了 `incremental_indexer`（因为段文件是 Immutable 的，生命周期交由 `LiveDocs` 和段合并管理）。
   - 删除了兼容性的老旧 `FieldHolder` 体系和冗长的包装器。

---

## [2026-02-10]

### Added

#### Parser Interface Refactoring

重构 Parser 接口设计，引入 `ValueTokenizer` 和 `ValueIDGenerator` 两个核心接口，使代码更加清晰和灵活。

**主要变更：**

1. **新增 `ValueTokenizer` 接口**
   - 用于 `DefaultEntriesHolder`，将值转换为字符串列表
   - 支持双向解析：
     - `TokenizeValue`: 索引阶段，解析布尔表达式的值
     - `TokenizeAssign`: 查询阶段，解析查询参数
   - GeoHashParser、NumberParser 等已实现此接口

2. **`ValueIDGenerator` 接口增强**
   - 添加 `Name()` 方法，用于标识解析器
   - 用于 `roaringidx` 包，将值转换为 uint64 ID
   - 保持向后兼容：`FieldValueParser` 作为别名保留

3. **GeoHashParser 现在同时实现两个接口**
   - `ValueTokenizer`: 供 `DefaultEntriesHolder` 使用，生成 geohash 字符串
   - `ValueIDGenerator`: 供 `roaringidx` 使用，生成 uint64 ID
   - 核心逻辑基于字符串生成，uint64 通过字符串转换获得，符合 geohash 自然流程

**API 变更：**

```go
// 新的接口定义
type ValueTokenizer interface {
    TokenizeValue(v interface{}) ([]string, error)   // 索引阶段
    TokenizeAssign(v interface{}) ([]string, error)  // 查询阶段
}

type ValueIDGenerator interface {
    Name() string
    ParseAssign(v interface{}) ([]uint64, error)
    ParseValue(v interface{}) ([]uint64, error)
}

// 向后兼容的别名
type FieldValueParser = ValueIDGenerator  // Deprecated
```

**使用方式更新：**

```go
// DefaultEntriesHolder: 使用 RegisterFieldTokenizer
holder := be_indexer.NewDefaultEntriesHolder()
holder.RegisterFieldTokenizer("tag", parser.NewNumberParser())
holder.RegisterFieldTokenizer("geo", parser.NewGeoHashParser(nil))

// roaringidx: 使用 ValueIDGenerator（即 FieldValueParser）
builder.ConfigureField("geo", roaringidx.FieldSetting{
    Container: roaringidx.ContainerNameDefault,
    Parser:    parser.NewGeoHashParser(nil),  // 自动适配 ValueIDGenerator
})
```

**向后兼容性：**

- `FieldValueParser` 作为 `ValueIDGenerator` 的别名保留，现有代码无需修改
- 所有原有 Parser 已实现 `Name()` 方法
- roaringidx 的使用方式保持不变

**文件改动：**
- `parser/types.go`: 新增接口定义和别名
- `parser/geohash_parser.go`: 实现双接口
- `parser/number_tokenizer.go`: 实现 ValueTokenizer 接口
- `parser/str_parser_hash.go`: 添加 Name() 方法
- `parser/range_parser.go`: 添加 Name() 方法

---

## [Unreleased] - 2026-02-08

### Added

#### 增量索引构建 (Incremental Index Building)

新增文档级缓存机制，支持增量索引构建，大幅提升广告检索等场景下的构建性能。

**主要特性：**

1. **Document.Version 字段**
   - 新增 `Version uint64` 字段到 Document 结构体
   - 由业务层提供版本号（时间戳或序列号）
   - Version = 0 表示不使用缓存（向后兼容）

2. **DocLevelCache 接口**
   ```go
   type DocLevelCache interface {
       Get(key DocCacheKey) (*DocCacheEntry, bool)
       Set(key DocCacheKey, entry *DocCacheEntry)
       Clear()
   }
   ```
   - 业务可自定义缓存实现（内存、Redis、文件等）
   - 提供内存缓存示例实现

3. **IndexerBuilder 集成**
   - 新增 `WithDocLevelCache(cache DocLevelCache)` Builder 选项
   - 自动检测缓存命中并恢复
   - 自动保存新编译结果到缓存

4. **Schema Hash 校验**
   - 计算字段配置的哈希值
   - Schema 变化时自动清空缓存
   - 避免配置变更导致的数据不一致

**技术细节：**

- **缓存粒度**：Document 级别，每个 Document 独立缓存
- **缓存内容**：序列化后的 TxData（通过 TxData.Encode() 生成）
- **恢复机制**：通过 holder.DecodeTxData() 解码，保持接口抽象
- **类型安全**：不依赖具体 Holder 类型，支持 Default、AC、Range 等所有 Holder

**性能表现：**

在示例场景中（3 个文档，1 个更新）：
- 全量构建：237µs
- 增量构建：70µs
- **性能提升：3.3x**

对于生产环境（百万级文档，5-10%更新率），预期可实现 **5-10x 性能提升**。

**文件改动：**

- `document.go`: 添加 Version 字段
- `doc_cache.go`: 新增缓存接口和结构定义
- `index_builder.go`: 集成缓存逻辑（restoreFromCache, captureConjResult）
- `example/incremental_indexer/main.go`: 使用示例
- `doc_cache_test.go`: 单元测试

**向后兼容性：**

- Version = 0 时行为不变，完全向后兼容
- 现有代码无需修改即可正常工作
- 可选启用增量构建功能

---

## [2023-03-25]

### Added

- 支持在同一个 Conjunction 中添加同一个 field 的逻辑表达
  - eg: `{field in [1, 2, 3], not-in [2, 3, 4]} and .....`
  - input field:4 => true
  - input field:3 => false（not 有更高逻辑优先级）
  - 本库实现对逻辑 true 更严格
  - 在 roaringidx/be_indexer 两份逻辑实现中保持一致
  - 更多细节见: `./example/repeat_fields_test`

---

## [Earlier Versions]

### Features

- Boolean expression indexing 核心实现
- Roaring bitmap based indexing
- AC 自动机模式匹配容器
- 数值范围容器（支持 >, <, between 等运算符）
- 自定义 Parser 和 Holder
- 支持多值特征查询
- Compacted index 模式（性能提升约 12%）

### Limitations

- 文档 ID 最大值限制：`[-2^43, 2^43]`
- 单个 Conjunction 数量小于 256 个
- 使用前需要为每个字段完成配置

## Migration Guide

### From Older Versions to v2026.02.08

1. **无需改动**：现有代码完全向后兼容
2. **启用增量构建**（可选）：
   ```go
   // 添加缓存
   cache := NewMemoryDocCache()
   builder := be_indexer.NewIndexerBuilder(
       be_indexer.WithDocLevelCache(cache),
   )
   
   // 设置 Version
   doc := be_indexer.NewDocument(id)
   doc.Version = uint64(updateTime.Unix())
   ```

## Contributing

欢迎提交 Issue 和 PR！

## License

MIT License - see [LICENSE](LICENSE) file for details.
