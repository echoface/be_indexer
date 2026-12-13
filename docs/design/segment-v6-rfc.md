# Segment v6 格式与检索架构 RFC

## 1. 背景与动机

Segment v5 完成了读写分离、基于 `K` 编码的单趟归并以及插件化容器体系，但在大规模生产与 Exact Top-K 场景下暴露出四个结构性瓶颈：

1. **EntryID 位布局制约 Top-K 与多子句跳过**：v5 采用 `[K(8) | conjIndex(8) | negSign(1) | abs(docID)(43) | flags(4)]`。同一文档的不同 Conjunction 被拆散在相距甚远的 `(K, conjIndex)` 前缀中；评分表（现 `ScoreTable`）不得不在每个 `(K, conjIndex)` 重启扫描（最坏 256×/K 组），且负 `DocID` 的符号-绝对值编码与有符号序相反，迫使评分表做额外分段旋转。
2. **伪零拷贝的元数据加载**：v5 的 `FlatDict` 在打开时将全部 `dictItem` 拷贝到 Go 堆（500 万 term 约 80MB 堆内存）；`RangeIndex` 也将全部 `nodes`、`pointKeys`、`pointOff` 解码到 Go 堆，且 32 位 `postOff` 限制了线段树 posting 区域不超过 4GiB。
3. **严格 `SchemaHash` 相等导致字段扩容死锁**：线上每新增一个可选定向字段，服务与离线构建之间就会因严格哈希不匹配产生滚动发布冲突。
4. **热路径分配与 I/O 冗余**：查询期每次词条命中产生 4 次堆分配（含无用的 `Term()` 装箱）；离线外部排序存在逐条无缓冲系统调用与逐条 `fstat`。

Segment v6 在保持核心 K-Groups 布尔归并简洁性的前提下，一次性解决上述全部结构性限制。

---

## 2. EntryID & ConjID v6 位布局

### 2.1 有符号 DocID 的保序偏置编码

合法 `DocID` 范围保持 `[-MaxDocID, +MaxDocID]`，其中 `MaxDocID = 0x7FFFFFFFFFF`（`2^43 - 1`）。

定义保序无符号偏置键：
```text
biasedDocID = uint64(docID + MaxDocID)
```

性质证明：
- 域映射：`[-MaxDocID, +MaxDocID]` 双射至 `[0, 2^44 - 2]`（`0x00000000000` 到 `0xFFFFFFFFFFE`），严格占 44 bit；
- 严格保序：对任意合法 `a, b`，`a < b ⇔ biased(a) < biased(b)`；
- 无溢出余量：`max(biasedDocID) + 1 = 0xFFFFFFFFFFF` 仍在 44 bit 内，不会向高位进位。

### 2.2 位布局定义

```text
ConjID (64-bit, 高 4 位保留为 0):
bits: 63    60 59    52 51                8 7        0
      +-------+--------+-------------------+----------+
      | 0 (4) | K (8)  | biasedDocID (44)  | index(8) |
      +-------+--------+-------------------+----------+

EntryID = (ConjID << 4) | polarity:
bits: 63    56 55               12 11       4 3   1  0
      +-------+-------------------+----------+-----+---+
      | K (8) | biasedDocID (44)  | index(8) | 0(3)| I |
      +-------+-------------------+----------+-----+---+
                                                     └─ 0=Exclude, 1=Include
```

哨兵值：`EndEntryID = 0xFFFFFFFFFFFFFFFF`。最大合法 `EntryID` 为 `(0xFF<<56) | (0xFFFFFFFFFFE<<12) | (0xFF<<4) | 1 = 0xFFFFFFFFFFFFEFF1 < EndEntryID`，永不冲突。

### 2.3 关键边界辅助函数与正确性

| 辅助函数 | 公式 | 语义 |
| :--- | :--- | :--- |
| `KStartEntryID(k)` | `uint64(k) << 56` | 第 `k` 组最小 EntryID |
| `DocStartEntryID(k, docID)` | `(uint64(k) << 56) \| (biased(docID) << 12)` | `(k, docID)` 首个可能条目（`index=0, Exclude`） |
| `DocNextEntryID(k, docID)` | `(uint64(k) << 56) \| ((biased(docID)+1) << 12)` | 严格越过 `(k, docID)` 全部 256 个子句（含 Include/Exclude） |

**核心收益**：
1. **单 K 组内 DocID 全局有序且连续**：`ScoreTable` 的区间剪枝（通过 `internal/scoreprune`）只需在 K 组边界重启（`kStep = 1 << 56`），不再受 `conjIndex` 数量影响，多子句规则下剪枝跳转跨度最高提升 256×。
2. **Doc 级整组跳过**：
   - 在 `matchConjunctions` 中，当某 `docID` 已被 `hiddenDocs` 隐藏时，直接将游标跳至 `DocNextEntryID(stepK, docID)`，一次性跳过该文档在当前 K 组的所有剩余 Conjunction。
   - 在 `TopKCollector` 的分数剪枝路径中，当某 `docID` 不可竞争或已在胜出堆中时，直接跳过该文档在当前 K 组的全部 Conjunction。
3. **评分表简化**：`ScoreTable` 输入本身按有符号 `DocID` 严格递增，转换后的 `biasedDocID` 天然严格递增，彻底消除正负切分与逆序拷贝。

---

## 3. Segment v6 二进制格式

### 3.1 总体信封

```text
[MagicNumber: "BEIDX\x00\x00\x06" (8B)]
[Per-Field Blocks (按字段名升序，每个 Block 8B 对齐；MetaBlock.BlockIndex 键为 `<len(field)>:<field>/<kind>`)]
  - postings: kind="postings" (8B 对齐 FlatPostingList 拼接)
  - index:    kind="dict" / "mph_dict" / "fst_dict" / "ac_matcher" / "ext_range"
[__wildcards Block (8B 对齐，BEIENT1 魔数 + uint64 count + N×uint64 EntryID)]
[MetaBlock (JSON, Version=6)]
[MetaOffset (uint64 LE, 8B)]
```

- `SegmentVersionV6 = 6`
- `FormatVersionSegmentV6 = "segment-v6"`
- `PostingEncoding = "conjid64-entryid64-v6"`

### 3.1.1 自描述倒排链格式（Raw LE64 与 Block128 块压缩）

Segment v6 的每条倒排链（无论位于独立 `BlockKindPostings` 还是 `RangeIndex` 内联 posting 区）均以 8 字节对齐的公共头部起始：

```text
Offset 0..3: Count (uint32 LE)  // EntryID 总数
Offset 4..7: Flags (uint32 LE)  // 0 = Raw LE64, 1 = Block128 (其他值拒绝)
```

- **Raw (`Flags == 0`, 默认显式 opt-in 基准)**：紧随 `[EntryID_0 .. EntryID_{Count-1}]`（每个 `uint64 LE`），总长 `8 + Count*8` 字节，天然 8B 对齐。
- **Block128 (`Flags == 1`, `Count >= 128` 时启用；短链 `Count < 128` 自动回退为 Raw)**：
  ```text
  Header (16B, 8B aligned):
    +0:  Count       (uint32 LE) // >= 128
    +4:  Flags       (uint32 LE) // = 1
    +8:  PayloadSize (uint32 LE) // 压缩块净字节数（不含末尾对齐填充）
    +12: BlockCount  (uint32 LE) // = ceil(Count / 128)

  Skip Table (+16, 8B aligned):
    blockMax: [BlockCount]uint64 LE // 每块最大 EntryID（小端对齐零拷贝映射）
    blockOff: [BlockCount]uint32 LE // 每块在 Payload 中的起始偏移（严格递增，blockOff[0]==0）
    skipPad:  0 或 4 字节 0         // BlockCount 为奇数时补 4B 使 Payload 8B 对齐

  Packed Blocks Payload (PayloadSize 字节，8B 对齐起始):
    每块最多 128 条（尾块 n ∈ [1,128]），布局：
      +0: mode        (uint8)     // 0=DocID快路径(≤44b), 1=v6 61-bit通用(≤61b), 2=64-bit无损回退(≤64b)
      +1: bitWidth    (uint8)     // 每 delta 固定位宽
      +2: baseEntryID (uint64 LE) // 块内首条 EntryID
      +10..: LSB-first 位打包的 n-1 个递增差值，长度 ceil((n-1)*bitWidth/8)

  Trailing Pad (0..7 字节 0):
    将整条倒排链补齐为 8 字节倍数，保证相邻倒排链始终 8B 对齐。
  ```
  - **v6 感知的 3 种块模式**：
    - `mode=0`（主导场景）：同块内 `K` 与低 12 位 `(conjIndex, reserved, incl)` 完全相同时，仅打包 `biasedDocID` 差值（`(e[i]-e[i-1]) >> 12`，位宽 `0..44`），避免浪费低 12 位。
    - `mode=1`（多子句/混含 Exclude/跨 K 边界）：当保留位 `(e & 0x0E) == 0` 时，剔除 3 个零保留位按 61-bit 保序打包（位宽 `0..61`）。
    - `mode=2`（通用无损兜底）：对任意有序 `uint64` 按 64-bit 差值打包（位宽 `0..64`）。
  - **零拷贝 Skip Table + 惰性块解码**：`PackedPostingCursor` 池化在 `CursorSink` 内（稳态 0 额外堆分配）。`SkipTo(target)` 先在零拷贝 `blockMax` 上倍增跳跃，仅在命中目标块时将该块解压到游标内联 `[128]EntryID` 缓冲；被跳过的块零解码 CPU 开销。
  - **构建期解耦配置**：`PostingEncoding`（Segment 级默认）与 `FieldPostingEncodings`（可选字段级覆盖）仅存在于构建选项（`SegmentBuilderOptions`、`BuildSegmentOptions`、`BuildSegmentsOptions`、`BuildDirectoryOptions`），**不进入 `core.Schema` 与 `SchemaHash`**。同一引擎或 Full+Delta 可无感混读 Raw 与 Block128 段，且所有 5 个内置容器（`default`、`mph_dict`、`fst_dict`、`ac_matcher`、`ext_range`）统一生效。

### 3.2 Zero-Copy `FlatDict` v6

块本身在段内 8 字节对齐。内部布局保持紧凑且天然 8 字节对齐：

```text
[Count          uint32 LE]  // offset 0
[TermDataOffset uint32 LE]  // offset 4, == 8 + Count*16
[Items          Count × 16B] // offset 8 (8-byte aligned!):
   [KeyOffset     uint32 LE]
   [PostingCount  uint32 LE]
   [PostingOffset uint64 LE]
[TermData       raw UTF-8 bytes ...]
```

- **零拷贝映射**：在小端主机且 `b` 起始地址 8 字节对齐时，直接通过 `unsafe.Slice((*dictItem)(ptr), count)` 借用 mmap 页，**0 堆分配**；大端或非对齐输入自动回退显式解码。
- **打开校验**：遍历验证 `KeyOffset` 单调性及字典序严格递增，但不复制 `items` 数组。
- **零拷贝查找**：提供 `FindString(term string)`（借用 `unsafe.Slice(unsafe.StringData(term), len(term))`），无论词长均无 `[]byte(term)` 分配。

### 3.3 Zero-Copy `RangeIndex` v6 (`BEIRNG3\0`)

彻底解决 v5 中 `uint32 postOff` 的 4GiB 限制与打开期全量堆拷贝：

```text
[Magic       "BEIRNG3\x00" (8B)]    // offset 0
[nodeCount   uint32 LE]             // offset 8
[pointCount  uint32 LE]             // offset 12
[nodes       nodeRecord × nodeCount] // offset 16 (8B aligned), 每项 24B 无 padding:
   [split    int64  LE]  // +0
   [postOff  uint64 LE]  // +8  (0=无 posting, 否则 postingRegion 偏移+1)
   [left     int32  LE]  // +16 (-1 表示叶节点)
   [right    int32  LE]  // +20 (-1 表示叶节点)
[pointKeys   int64  × pointCount]   // 8B aligned
[pointOff    uint64 × pointCount]   // 8B aligned (0=无效, 否则 postingRegion 偏移+1)
[postingRegion: 8B aligned FlatPostingList 拼接] // 天然 8B 对齐，无需额外填充
```

- 小端对齐主机上，`nodes`、`pointKeys`、`pointOff` 与 `postingRegion` 全部零拷贝借用 mmap；大端或非对齐输入自动显式解码。
- `validate()` 沿用迭代 DFS 证明无环、无共享子节点、无不可达节点，且验证全部 `pointKeys` 严格递增及全部 `postOff` 合法与 8B 对齐。

---

## 4. 增量 Schema 向前兼容演进规则

段文件 `MetaBlock.Fields` 与 `MetaBlock.SchemaHash` 仍严格自检（确保段内元数据未被篡改）。

在 `NewBooleanEngine` 和 `loader` 加载阶段，校验规则升级为**超集兼容模型**（`core.ValidateSchemaCompatible(artifactSchema, runtimeSchema)`）：
- `Manifest` 新增 `Fields`（由 `Publish` / `builder.NewSnapshotManifest` 自动写入，并与 `Manifest.SchemaHash` 做一致性自检），每个 Segment 的 `MetaBlock.Fields` 也与 `MetaBlock.SchemaHash` 做一致性自检；
- 对段/Manifest 中声明的每一个字段 `f`，运行时 `Schema` 中**必须存在** `f`，且归一化后的 `(IndexType, Encoder)` **完全一致**；
- 运行时 `Schema` 中可以包含段中尚未出现的新字段 `f_new`；这些字段在构建 `runtimeField.indexes` 时直接跳过不含该字段的旧段（查询零开销且不报错）。
- 禁止的行为（仍严格拒绝）：删除旧段仍在使用的字段、修改已有字段的 `IndexType` 或 `Encoder`。

**线上收益**：业务新增可选定向字段时，可安全按“先灰度上线新 Schema 服务 → 再发布包含新字段的 Full/Delta 索引”的标准流程平滑升级，无滚动死锁。

---

## 5. 查询热路径与容器接口 v6

为消除热路径 `MatchQuery` 的 4 重堆分配（`&FlatPostingList`、`&flatPostingCursor`、`core.Term` 装箱、`[]PostingIterator` 切片），v6 对底层容器和游标接口做如下精简：

1. `core.PostingIterator` 精简为纯检索原语：
   ```go
   type PostingIterator interface {
       Current() EntryID
       SkipTo(target EntryID) EntryID
       ReachEnd() bool
   }
   ```
   移除热路径从不使用的 `Term()` 方法（调试/排障由独立的 `Explain` 与 `Observer` 承担）。
2. `segment.BlockContext` 携带查询级游标收集器与复用池：
   ```go
   type CursorSink struct {
       Iters []core.PostingIterator
       // 内部复用 flatPostingCursor 值数组，避免每次命中单独逃逸到堆
   }
   ```
   `IndexReader.MatchQuery(ctx *BlockContext, field core.FieldName, query any) error` 将命中的游标直接追加到 `ctx`，配合 `SegmentReader` 打开期已完成的 `IndexValidator` 校验，查询热路径无需再分配 `FlatPostingList` 包装结构或返回临时切片。
3. 统一所有容器（含 `default`）走 `sync.RWMutex` 保护的 `segment.registry`。

---

## 6. 预留扩展与暂不纳入项

- **Forward Matcher 块**：未来可在 Segment 中新增独立 `__forward` 块与 `BlockKindForward`，不影响现有 v6 块解析与校验逻辑。
