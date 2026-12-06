# be_indexer 架构升级与优化实施计划

> 本计划面向**最终最优架构直接演进**，不做会与最终态冲突的中间态优化，允许对外部接口与物理段格式进行破坏性升级（Segment v5 → Segment v6）。

---

## 一、核心目标与原则

1. **正确性优先**：修复维护策略误触发、Geo 注册断层、静默数值截断/溢出、空 Delta 统计失真等生产级问题；全链路通过 `oracle` Shadow Testing 与 `-race` 并发测试验证。
2. **现代最优架构**：一次到位落地 **Segment v6**（`EntryID` 新位布局 + 真正零拷贝的 `FlatDict`/`RangeIndex` + 64-bit Range posting 偏移 + 增量 Schema 向前兼容演进）。
3. **极致性能**：
   - 查询热路径：重构 `MatchQuery` 为无额外装箱的 append/arena 风格、消除热路径 `Term()` 装箱、去除编码期 `reflect`/`fmt.Sprintf`/单值 `map`、`FieldCursor` 单迭代器快路径 + 强类型 `siftDown`、消除 Exclude 路径双 `Sort()`、`CompositeEngine` 共享一次查询编码且 Top-K 优先跑 Delta。
   - 构建与外部排序：全链路 `bufio` 缓冲、消除 `keyedRunReader` 逐条 `fstat`、流式写盘同步计算整文件 SHA-256、溢写阈值升级为**字节预算 (`MaxSpillBufferBytes`)**、`DeltaIndexBuilder` 统一走流式构建。
   - 线上热更新：`Holder.Reload()` 复用未变更的 `FullEngine`，避免每轮 Delta 刷新重读/重校验/重 mmap 整个 Full 索引。
4. **使用者体验与运维完备性**：补齐 `context.Context` 取消/超时与步数熔断、`>=`/`<=`/`NotBetween` 及多值 Range 查询、布尔 AST → DNF 编译器（含区间交并归一化与防爆炸保护）、Schema-aware `Explain` 排障工具、历史代目录 GC 辅助工具。

---

## 二、完整优化事项清单

### Track 1：Segment v6 RFC 与核心底层升级（详见 `docs/design/segment-v6-rfc.md`）

- [x] **1.1 编写 Segment v6 RFC**（`docs/design/segment-v6-rfc.md`）并完成严格自审。
- [x] **1.2 `ConjID` / `EntryID` v6 位布局重构**（`core/id_types.go`）
  - 新布局：`ConjID = [reserved(4) | K(8) | biasedDocID(44) | conjIndex(8)]`，`EntryID = [K(8) | biasedDocID(44) | conjIndex(8) | reserved(3) | incl(1)]`。
  - `biasedDocID = uint64(docID + MaxDocID)`，与有符号 `DocID` 严格单调同序。
  - 新增 `DocStartEntryID(k, docID)` / `DocNextEntryID(k, docID)`，支持 Doc 级整组跳过。
  - 更新 `BlockMaxScoreTable`：去除负 ID 反转与分段旋转，`NextCompetitive` 仅按 K 重启（`kStep = 1 << 56`，重启次数最高降 256×）。
  - 更新 `TopKCollector.NextCandidate` 与 `matchConjunctions`（`liveDocs` 隐藏文档与 `obs==nil` 已命中文档支持整 Doc 跳过）。
- [x] **1.3 Segment v6 物理格式与零拷贝读路径**（`segment/`）
  - `MagicNumber = "BEIDX\x00\x00\x06"`，`SegmentVersionV6 = 6`，`FormatVersionSegmentV6 = "segment-v6"`，`PostingEncoding = "conjid64-entryid64-v6"`。
  - **Zero-Copy `FlatDict` v6**：8 字节对齐 `[]dictItem`（16B/项），小端对齐 mmap 零堆分配加载；新增 `FindString(string)` 零拷贝查找。
  - **Zero-Copy `RangeIndex` v6 (`BEIRNG3\0`)**：`postOff` / `pointOff` 升级为 `uint64`（彻底消除 4GiB 限制），`nodeRecord` 为 24B 无 padding 8B 对齐，`nodes` / `pointKeys` / `pointOff` 在小端对齐 mmap 上零堆分配加载。
  - 统一 `IndexNameDefault` 注册进入 `segment.registry`；所有注册表加 `sync.RWMutex`；`SegmentReader.Close()` 使用 `sync.Once` 保证并发幂等安全。
- [x] **1.4 向前兼容的增量 Schema 演进**（`core/schema.go`, `engine/boolean_engine.go`, `loader/loader.go`, `manifest/manifest.go`）
  - 保留 `MetaBlock.Fields` 与 `SchemaHash` 完整性校验，并在 `Manifest` 中嵌入规范 `Fields`；引擎和 Loader 通过 `ValidateSchemaCompatible` 允许运行时 Schema 为旧段 Schema 的超集。

- [x] **1.5 物理层 Block128 倒排链块压缩（Option B，全容器透明支持）**（`segment/posting_block128.go`, `segment/posting_list.go`, `builder/`, `api_segment.go`）
  - 复用每条倒排链 8B 公共头 `[Count u32 | Flags u32]`（`0=Raw LE64`，`1=Block128`），短链阈值 `Block128MinCount = 128`（`< 128` 自动回退 Raw）。
  - 实现 v6 感知 3 模式位打包（`mode 0` DocID 44-bit 快路径、`mode 1` 61-bit 通用、`mode 2` 64-bit 无损兜底）+ 8B 对齐零拷贝 Skip Table (`blockMax`/`blockOff`) + 惰性块解码 `PackedPostingCursor`（池化于 `CursorSink`，稳态 0 额外堆分配）。
  - 在 `SegmentBuilderOptions` / `BuildSegmentOptions` / `BuildSegmentsOptions` / `BuildDirectoryOptions` 提供 Segment 级 `PostingEncoding`（零值 `PostingEncodingRaw` 显式 opt-in）与字段级覆盖 `FieldPostingEncodings`，完全解耦于 `core.Schema` / `SchemaHash`，5 个内置容器（`default`、`mph_dict`、`fst_dict`、`ac_matcher`、`ext_range`）及 Full+Delta 无缝支持。
  - 实测效果（Ryzen 7 5700G）：100k 单链顺序 DocID 压缩 **26.92×**、Snowflake 稀疏 DocID 压缩 **3.01×**；50k 完整段文件顺序 DocID 压缩 **9.42×**、Snowflake 压缩 **2.50×**；查询稳态 **0 额外 alloc**；`FuzzBlock128Posting` 117 万次执行 0 panic。

### Track 2：P0 正确性与生产运维缺陷修复

- [x] **2.1 修复 `api_maintenance.go` 评估逻辑**
  - `MajorTombstoneRatio` 改为按 `DeletedDocsRatio = DeletedDocCount / FullDocCount` 判定；修复空 Delta（`emptyDocIDsSidecarChecksum`）误判 `ChangeCountsAvailable = false` 的问题。
- [x] **2.2 统一 Geo 编码器并消除注册断层**
  - 移除未注册、与 `proximitygeo` 冲突的旧 `parser/geohash_parser.go` 及 `tokenizerFactory["geohash"]`，统一采用 `container/geo` (`proximitygeo`)。
- [x] **2.3 修复静默数值截断与无符号回绕**
  - `NumberTokenizer`、`ParseIntegerNumber`、`ParseRangeExpr` 拒绝非整数浮点（如 `18.9`）与 `uint64 > math.MaxInt64` 溢出；保留 JSON 精确整数浮点（如 `20.0`）。
- [x] **2.4 修复 `Holder.Reload()` 全量索引复用与共享评分**
  - `Holder` 按 `refFull` 引用计数复用未变更的 `FullEngine`，暴露 `FullLoadCount()`、`FullReuseCount()`、`ScoreSource()`、`ReloadContext(ctx)`；`loader.go` 使用 `NewDocVisibilityMaskFromBitmap` 整块克隆 roaring64。
- [x] **2.5 修复构建选项透传与清理死代码/裸输出**
  - `BuildSegmentsFromDocs` 透传 `IgnoreUnindexedFields`；移除 `core/definitions.go` 裸 `fmt.Println` 及死代码（`DumpStepInfo`、`IndexerSettings`、`util/compressor.go`、`util/condition_panic.go`、`util/binary_helper.go`、`util/math_helper.go`、`util/slice_util.go` 冗余函数）。

### Track 3：构建与外部排序 I/O 全面重构

- [x] **3.1 `SortedPostingMerger` 与 `entryRunAccumulator` 缓冲 I/O + 消除逐条 `fstat`**
  - `keyedRunReader` 打开时 `Stat()` 一次缓存 `fileSize`；`SortedPostingMerger` 与 `entryRunAccumulator` 全部使用 64KB `bufio.Writer`/`bufio.Reader` 与复用编码缓冲。
- [x] **3.2 字节预算溢写 (`MaxSpillBufferBytes` / `MaxBufferBytes`)**
  - 用字节预算替代 `MaxDistinctKeysInMemory`，低基数热点 key 也能按内存预算准确溢写。
- [x] **3.3 流式构建单趟 SHA-256 与 Delta 流式化**
  - `FullIndexBuilder` 与 `DeltaIndexBuilder` 共用 `startStreamingSegment`，通过 `bufio.Writer` + `io.MultiWriter(bw, sha256.New())` 单趟产出段文件与整文件 SHA-256。
- [x] **3.4 优化 `RangeBuilder` 内存峰值**
  - `RangeBuilder.Build()` 流式扫描 `MergeIter` 直接产出有序 `pointKeys`/`pointOff`，仅对 true ranges (`Lo < Hi`) 构造线段树。

### Track 4：在线查询热路径极致优化

- [x] **4.1 零装箱 `MatchQuery`、`core.QueryKey` 与 Scratch 游标池化**
  - 引入值类型 `core.QueryKey`（零 boxing 传递 `string`/`int64`）与 `parser.AssignmentAppender`；移除 `PostingIterator.Term()`；`retrieveScratch` 池化 `segment.CursorSink`（`FlatPostingCursor` 值数组）与 `segment.BlockContext`；`ACIndex.MatchQuery` 使用栈数组 `[16]PostingRef`。
- [x] **4.2 编码热路径去反射、去 `fmt.Sprintf`、去单值 `map`**
  - `util.DistinctString` 增加 `len <= 2` 零分配快路径；`ValuesToStrings`/`NumberTokenizer`/`ParseIntegers` 全部去反射改用 `strconv`；`CompositeEngine` 共享一次 `encodeQueries`。
- [x] **4.3 `FieldCursor` 与 `matchConjunctions` 精简**
  - `FieldCursor` 单迭代器直通快路径 + 强类型 `siftDown`；Exclude 路径合并为 `AdvanceAllBelow` 单次 `Sort()`；`CompositeEngine` Top-K 优先跑 Delta 预热阈值。
- [x] **4.4 查询超时取消与熔断保护**
  - 新增 `WithContext(ctx)`、`WithMaxSteps(maxSteps)` 与 `ErrQueryStepLimitExceeded`。

### Track 5：使用者体验与运维工具补全

- [x] **5.1 扩展比较运算符与多值 Range 查询**
  - 新增 `ValueOpGTE`/`ValueOpLTE`、`GreaterOrEqual`/`LessOrEqual`/`NotBetween`/`ExcludeGT/LT/GTE/LTE` 及 `ext_range` 多点切片查询。
- [x] **5.2 布尔 AST → DNF 规则编译器（`expr` 包）**
  - 实现 `expr.Compile`（De Morgan 下推、区间交集自动合并、矛盾剪枝、`MaxConjunctions` 爆炸保护）。
- [x] **5.3 Schema-aware `Explain` 诊断 API**
  - 实现 `oracle.ExplainDocument` / `be_indexer.ExplainDocument`，全容器覆盖并输出可读诊断报告。
- [x] **5.4 历史代清理工具 `GCGenerations`**
  - 实现 `manifest.GCGenerations` / `be_indexer.GCGenerations`（含 `KeepManifests`、`MinAge`、`DryRun` 安全保护）。
- [x] **5.5 文档与契约全量同步**
  - 同步更新 `README.md`、`AGENTS.md`、`docs/README.md`、`docs/design/segment-v6-rfc.md`、`docs/design/topk.md`、`be_indexer.go`。

---

## 三、重大抉择与 Tradeoff（留作后续讨论，本次不强行落地）

以下三项属于高复杂度或强依赖业务特征的架构抉择，本次在 Segment v6 设计中**预留扩展位**，具体形态留待后续结合线上业务分布讨论决策：

1. **Forward Matcher + 自适应 Top-K 查询路由**
   - **Tradeoff**：对宽查询 + 小 N + 独立分布分数场景，按全局分数顺序正向验证文档只需验证 `O(N/p)` 条文档；但需要额外持久化/映射一份不可变 Forward Document 存储，增加离线存储、内存占用与版本对齐复杂度。
   - **当前决策**：延续 `docs/design/topk.md` 结论，先以 Segment v6 解决 EntryID 前缀重启（256× 减少）与 Delta 优先预热阈值，Forward Matcher 留作独立下一阶段设计评审。
2. **单次查询内跨段/跨层并行扇出**
   - **Tradeoff**：高 QPS 在线服务靠并发请求打满多核，单查询内开 goroutine 会增加调度/同步/缓存伪共享开销并降低总吞吐；仅在极低 QPS + 超大单查询场景有利于降 P99。
   - **当前决策**：保持单查询串行执行，后续按需以显式 opt-in 方式评估。
3. **测试框架迁移（`goconvey` → 标准库 `testing`）与第三方测试依赖清理**
   - 现有 22 个测试文件依赖 `goconvey`；本次新增测试全部采用纯 Go 标准库 `testing`，旧测试保持稳定以减少无关机械 diff。`github.com/anknown/ahocorasick` 仅在单测 `ac_cjk_test.go` 作为对照参考，后续可迁至独立 test module 或内嵌纯 Go 参考实现以彻底净化 `go.mod`。

---

## 四、端到端验证与 Review 验收标准

1. **功能与语义正确性**：
   - `go vet ./...` 零告警；
   - `go test -race -count=1 ./...` 全部包 100% 通过；
   - 覆盖 `oracle` 随机 Shadow Testing（单段、多段、Full+Delta、Top-K、Range 多值与 `>=`/`<=`/`NotBetween`、AST→DNF 编译前后等价性）；
   - 覆盖 Segment v6 损坏输入/边界溢出/非对齐与大端回退解码单测；
   - 覆盖 `Holder.Reload()` Full 复用验证（验证复用前后 Full 指针/打开次数）、增量 Schema 演进验证、`Context` 超时取消验证。
2. **性能回归对比**：
   - 对比优化前后 `BenchmarkRetrieveHighK`、`BenchmarkTopK`、`BenchmarkCompositeEngineFullVsFullDelta` 的 `ns/op`、`B/op`、`allocs/op`；
   - 对比优化前后构建外部排序吞吐与内存占用。
