# 自定义容器、编码器与 ExplainDocument 扩展指南

本文面向需要在 `be_indexer` 上扩展自定义值类型、空间/子串编码器或物理索引容器的开发者，同时说明如何接入 `ExplainDocument` 诊断链路并保证与线上 `Engine.Retrieve` 完全一致。

可运行完整示例：

- 自定义容器模板：[examples/custom_container/](../../examples/custom_container/example.go)
- 综合扩展 + Explain 闭环示例：[examples/extensions/main.go](../../examples/extensions/main.go)（运行 `go run ./examples/extensions`）

---

## 1. 选型：三条扩展路径

| 扩展路径 | 需要实现的接口 | 物理块 / 容器 | 适用场景 | 仓库参考 |
| :--- | :--- | :--- | :--- | :--- |
| **路径 A：值分词器** | `parser.ValueTokenizer` + `RegisterValueTokenizer` | 复用 `default` / `mph_dict` / `fst_dict` | 把领域值映射为单个或多个精确字符串 term | `parser/number_tokenizer.go` |
| **路径 B：内置或自定义编码器** | `parser.PredicateEncoder`（可选 `AssignmentAppender` / `ExplainDetailFormatter`）+ `RegisterPredicateEncoder` | 复用 `default` / `mph_dict` / `fst_dict` | 构建侧展开与查询侧前缀/集合展开不对称（如 Geo 覆盖网格、层级类目） | [container/geo/encoder.go](../../container/geo/encoder.go) |
| **路径 C：自定义索引容器** | `segment.IndexBuilder` + `IndexReader` + `IndexValidator` + `RecordMatcher` + `RegisterIndex` | 写入独立 block（块 `kind` 须等于注册的 `IndexType`） | 自定义检索数据结构（前缀树、区间树、特殊近似结构），但Posting 存储仍复用 `FlatPostingList` / `Block128` | [examples/custom_container/example.go](../../examples/custom_container/example.go) |

> [!TIP]
> 只要约束可以归约为有限字符串集合匹配（包括 Geo 网格覆盖、简单多版本号前缀集合），优先选**路径 B**，直接复用经过充分测试的 `FlatDict`、`Raw`/`Block128` 倒排存储与 `segment.ExactTermMatcher`。仅当查询无法仅靠词典查表完成（例如前缀归并、区间刺穿、专用 Trie）时才需实现**路径 C**。

---

## 2. 内置 Geo 半径检索（`container/geo` / `proximitygeo`）

`proximitygeo` 已内置在主模块 `github.com/echoface/be_indexer/container/geo` 中（路径 B 的标准范例），无需额外子模块，只需导入即可在 `Schema` 中启用：

```go
import (
	"github.com/echoface/be_indexer"
	"github.com/echoface/be_indexer/container/geo"
)

schema := be_indexer.Schema{
	"city": {IndexType: be_indexer.IndexNameDefault},
	"loc":  {IndexType: be_indexer.IndexNameDefault, Encoder: geo.EncoderName},
}

bjCircle := geo.GeoParam{Lat: 39.9042, Lng: 116.4074, Radius: 5000} // 单位：米，范围 (0, 1_000_000]
doc := be_indexer.NewDocument(1).AddConjunction(
	be_indexer.NewConjunction().
		In("city", "bj").
		In("loc", bjCircle),
)

// 查询侧：传入单个点、指针或点切片
assigns := be_indexer.Assignments{
	"city": "bj",
	"loc":  geo.GeoQuery{Lat: 39.9080, Lng: 116.4100},
}
```

关键契约与能力：

- **构建侧支持类型**：`geo.GeoParam`、`*geo.GeoParam`、`[]geo.GeoParam`（多个圆自动去重并排序，保持分段字节确定性；空切片返回 `core.ErrEmptyConstraint`，`nil` 指针报错）。
- **运算符约束**：仅支持等值类检索（`ValueOpEQ`，即 `In` / `Include` / `NotIn` / `Exclude`）；其他运算符显式返回 `core.ErrUnsupportedPredicate`。
- **查询侧支持类型**：`geo.GeoQuery`、`*geo.GeoQuery`、`[]geo.GeoQuery` 以及 `nil` / nil 指针 / 空切片（返回空查询键，行为与 `default`/`number` 编码器一致）。
- **ExplainDocument 增强诊断**：`geo.Encoder` 实现了 `parser.ExplainDetailFormatter`，命中与未命中时均会在 `PredicateExplain.Detail` 中输出查询点 Geohash、命中 cell、目标圆心/半径/精度，方便定位距离边界或 Exclude 否决原因。

详细精度参数与误差边界见 [proximitygeo 架构文档](../architecture/indexes/proximitygeo.md)。

---

## 3. 从零编写自定义容器（路径 C 清单）

以 [examples/custom_container/example.go](../../examples/custom_container/example.go) 为模板，一个生产可用的自定义容器需要完成以下 7 项实现与自检：

### 3.1 编码器（`parser.PredicateEncoder` + 可选快速路径）

```go
type Encoder struct{}

func (Encoder) EncodeConstraint(expr *core.Constraint) ([]parser.EncodedRecord, error) {
	// 1. 校验 Operator、值类型与非空/合法性（空规则返回 core.ErrEmptyConstraint）
	// 2. 输出去重并确定性排序后的 []parser.EncodedRecord
}

func (Encoder) EncodeAssignment(value any) ([]parser.EncodedQuery, error) {
	return (Encoder{}).AppendAssignment(value, nil)
}

// 实现 parser.AssignmentAppender 以消除查询编码热路径切片分配
func (Encoder) AppendAssignment(value any, dst []parser.EncodedQuery) ([]parser.EncodedQuery, error) {
	// 处理 nil / 空切片时直接返回 dst, nil
	// 将查询值追加为 core.StringQueryKey(...) / core.Int64QueryKey(...) / core.AnyQueryKey(...)
}
```

### 3.2 构建器（`segment.IndexBuilder`）

推荐复用 `segment.NewSortedPostingMergerFromEnv(env)` 管理倒排列表：它会自动遵守外排内存预算（`MaxBufferBytes` / `TmpDir`）与 Segment 级/字段级倒排编码（`Raw` vs `Block128`）：

```go
func (b *MyBuilder) AddRecord(record any, entries []core.EntryID) error {
	return b.merger.Add([]byte(record.(string)), entries)
}

func (b *MyBuilder) Build(bw segment.BlockWriter) error {
	_, err := b.merger.WritePostings(bw, func(key []byte, ref segment.PostingRef) error {
		// 记录 (string(key), ref)
		return nil
	})
	if err != nil || len(b.terms) == 0 {
		return err
	}
	// 关键：WriteBlock 的 kind 参数必须与 RegisterIndex 注册的 IndexName 一致，
	// SegmentReader 打开时会用长度前缀键校验块身份与完整性。
	return bw.WriteBlock(IndexName, encodedIndexBlock)
}
```

### 3.3 只读器与跨块校验（`segment.IndexReader` + `segment.IndexValidator`）

1. **防损坏 / 防 OOM 解析**：构造方法在解析条目表前校验头部长度、`count` 上界（单条最小字节数防整数溢出和巨额分配）与无多余尾字节（参考 `NewPrefixReader`）。
2. **零拷贝游标发射**：`MatchQuery(ctx *segment.BlockContext, field core.FieldName, query core.QueryKey) error` 必须并发安全，并通过 `ctx.EmitPostingRef(ref)` 将命中的倒排引用交给复用池（自动兼容 Raw 与 Block128）。
3. **打开期跨块校验**：实现 `segment.IndexValidator` 对索引块内保存的每一个 `PostingRef` 调用 `segment.ValidatePostingRef(ctx.PostingBlock, ref)`：

```go
func (r *MyReader) Validate(ctx segment.BlockContext) error {
	for _, e := range r.entries {
		if err := segment.ValidatePostingRef(ctx.PostingBlock, e.ref); err != nil {
			return fmt.Errorf("my_index: term %q ref: %w", e.term, err)
		}
	}
	return nil
}
```

### 3.4 注册容器与 `Match` 解释器

```go
func init() {
	parser.RegisterPredicateEncoder(IndexName, func(core.FieldName, core.FieldOption) (parser.PredicateEncoder, error) {
		return Encoder{}, nil
	})
	segment.RegisterIndex(IndexName, segment.IndexDef{
		Reader:  func(b []byte) (segment.IndexReader, error) { return NewMyReader(b) },
		Builder: func(env segment.BuilderEnv) segment.IndexBuilder { return NewMyBuilder(env) },
		// 精确等值字典可直接传入 segment.ExactTermMatcher；
		// 自定义语义须传入与 MatchQuery 等价的 RecordMatcher，否则 ExplainDocument fail-closed。
		Match:   myRecordMatcher,
	})
}
```

---

## 4. `ExplainDocument` 扩展架构与一致性契约

`ExplainDocument` 不依赖线上 segment 文件，但必须保证**与真实引擎 `BuildSegment` + `Engine.Retrieve` 100% 行为等价**：

```mermaid
flowchart TD
    IN["ExplainDocument(schema, doc, assigns, opts...)"] --> VAL["1. 编译 SchemaCodec & ValidateExplainable"]
    VAL -->|"任一字段容器无 IndexDef.Match"| FAIL["Fail-Closed 返回 ErrExplainUnsupported"]
    VAL -->|"默认（未开启 WithExplainSkipInvalidFields）"| PRE["预检 assigns 中所有已索引字段 EncodeAssignment"]
    PRE --> DOC["2. 校验 DocID / Conjunction 数 / 重复 Include / IgnoreUnindexedFields"]
    DOC --> PRED["3. 逐 Predicate: EncodeConstraint → EncodeAssignment → segment.MatchRecord"]
    PRED -->|"构造失败 / ErrEmptyConstraint / Include 或 Exclude 编码错"| BREJ["Valid=false, Matched=false"]
    PRED -->|"容器 MatchRecord(IndexDef.Match) 报错（始终硬失败）"| MERR["立即中止并返回 error"]
    PRED -->|"容器 MatchRecord(IndexDef.Match) 决定真实命中与 PredicateStatus"| MATCH["计算 Satisfied & MatchedDetails"]
    MATCH -->|"可选: Encoder.(parser.ExplainDetailFormatter)"| FMT["FormatExplainDetail 仅润色人类可读 Detail（不改变命中真值）"]
```

核心不变式：

1. **真值唯一来源（Truth Invariance）**：是否命中、`PredicateExplain.Status`、`Satisfied` 以及 `MatchedDetails` **完全且仅由 `IndexDef.Match`（`segment.RecordMatcher`）决定**；可选的 `parser.ExplainDetailFormatter` 只能定制人类可读的 `PredicateExplain.Detail` 文本（返回 `""` 时保留默认明细），绝不会把未命中变成命中。
2. **Fail-Closed 保护**：任何 `IndexDef.Match == nil` 的自定义容器都会在进入求值前直接返回 `be_indexer.ErrExplainUnsupported`，绝不静默降级为等值比较（从而杜绝前缀/空间/区间容器出现假阴性或假阳性诊断）。
3. **默认 Fail-Fast 与可选跳过脏字段对齐**：
   - 默认行为：像 `Engine.Retrieve` 一样提前编码 `assigns` 中所有 schema 已知字段（即使当前 `doc` 未引用该字段），任意赋值编码或容器 `MatchRecord` 错误立即中止并返回错误。
   - `WithExplainSkipInvalidFields(true)`（对应 `WithSkipInvalidFields()`）：仅当字段的 `EncodeAssignment` 报错时跳过该字段并标为 `PredicateEncodeError`（Include 抑制、Exclude 绕过）；**容器 `MatchRecord` / `MatchQuery` 错误永远硬失败，绝不跳过**。
4. **对等回归测试清单（Parity Checklist）**：编写新容器/编码器时，至少对以下 6 类场景同时跑通 `BuildSegment` + `Engine.Retrieve` 与 `ExplainDocument` 并断言结果一致：
   - 正向 Include 命中与未命中；
   - Exclude 命中否决与未触发；
   - 缺字段、`nil` 值、多值切片；
   - 构建期非法约束（空值、`ErrEmptyConstraint`、坏类型、未建索引字段 `IgnoreUnindexedFields` 开关）；
   - 默认 fail-fast、`WithSkipInvalidFields()` / `WithExplainSkipInvalidFields(true)` 以及容器 `MatchQuery`/`MatchRecord` 报错必失败；
   - 大量条目下开启 `PostingEncodingBlock128` 与损坏 `PostingRef` 时的 `IndexValidator` 打开期拒绝测试。
