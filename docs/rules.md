# 怎么写一条诊断规则(rule/v1)和它的案例(case/v1)

规则 = 「症状 + 证据条件 → 原因 + 修复层 + 修法 + 效果确认」(设计书 §4.1)。产品自带的通用规则在 `rules/`,
使用方自己的规则放在使用方的数据仓库。每条规则至少要有一个**命中案例**和一个**不命中案例**,否则 `remedy rule test` 不通过。

## 1. 规则文件

一个 YAML 文件一条规则(也可以用 `---` 放多条)。字段和 `internal/contract` 的 `Rule` 一致,写错字段名会报错。

```yaml
schema: rule/v1
id: hotspot-row-lock              # 小写字母、数字、-;整个目录里唯一
category: hotspot                 # 稳定的类别 id: 按它统计准确率,不要随便改
when:                             # 对哪些症状生效;不写 = 全部
  symptom: [latency-burn, hotkey-skew]
  target_kind: [factory-api]
evidence:                         # 只读查询;名字是 match 里的变量名([a-z][a-z0-9_]*)
  - name: top3_share
    source: prometheus
    query: 'max(max_over_time(factory_hotkey_top_share{api="$api",top="3"}[1h]))'
    window: 1h
  - name: cpu_ratio
    source: prometheus
    query: '...'
match: label.concurrent != "是" && top3_share >= 0.8 && cpu_ratio < 0.7
cause: "同一行被大量并发更新, 请求在等行锁(热点)"   # 含「: 」时要加引号
layer: L2                         # L0 不修 / L1 资源配置 / L2 规格 / L3 代码 / L4 工厂
excludes: [L1-scale-out]          # 明确排除的修法,会写进 PR 说明
priority: 20                      # 多条规则同时命中时大的优先
fix:                              # L0 不能写;其他层必须写
  plugin: api-factory
  op: set
  file: $label_design_file
  path: 同时抢
  value: 是
  needs_human: []                 # 必须由人填的字段(平台永远不填)
verify:                           # 合并上线后怎么确认修好了
  source: prometheus
  query: '...'
  expect: '< 0.5'                 # <op> <值>, op 是 < <= > >= == != ;以 > 开头一定要加引号
  within: 7d
  hold: 1h
```

### `manual`: 修法插件做不了的人工改动

原因明确、但改动不在任何修法插件里(调大 ResourceQuota、改回 Service 的 selector、调大 HPA 的 maxReplicas)时, 不写 `fix`,
写 `manual`: 一句话说人要改什么(模板变量照样替换)。结论照常(L1 / L2), 没有 FixSpec → 事件只出报告, 报告里写这句话。
`fix` 和 `manual` 互斥; L0 两个都不能写; L3 / L4 不能写 `manual`(它们是 issue)。例: `rules/pod-unschedulable.yaml`。

### 模板变量

evidence 的 query、fix 的所有字符串(包括 `value` 和 `fields` 里嵌套的)、verify 的 query / expect / within / hold 都会替换:

| 变量 | 取值 |
|---|---|
| `$api` `$namespace` `$name` | 症状目标的字段(空 = 错误) |
| `$label_<k>` | 目标标签 k,没有再找症状标签 k |
| `$annotation_<k>` | 症状的 annotation k |
| `$$` | 一个 `$` |

**变量没有值就是错误**,不会替换成空字符串。这条规则对这个症状不参与诊断,原因记在诊断结果里。
替换进 query 的值不能含 `"` `\` `{` `}` 反引号和换行(标签来自告警,不可信)。

上下文插件会给 factory-api 目标设置这些标签: `procedure`(`rpc_requests_total{procedure=...}` 的值)、`api_kind`(query|write)、
`default_qps`、`default_p99_seconds`(api-factory hotspots.md §3 的平台默认)、`design_file`、`concurrent`(同时抢 的当前值: 是|否|不确定|空)。

### match

用 [expr](https://expr-lang.org) 写的布尔表达式,能用的名字:

- 每个 evidence 的名字: 数值(float64)。**任何一个证据没有值(查询没有结果 / NaN)规则就不命中**,原因是「缺少证据: …」。
  所以只把真正需要的查询写成 evidence。空结果想当 0 用,在 PromQL 里写 `... or vector(0)`。
- `label`: 合并后的字符串标签(目标标签优先),例如 `label.concurrent != "是"`、`label.external == "true"`。

顶层用 `&&` / `and` 连起来的每一段会单独求值: 诊断结果里每个证据的 `expect` / `holds`,以及不命中时的原因,都按这些段来写。
所以尽量把条件写成「一段一个事实」的形式。

### 数值上下文: `source: literal`

`source: literal` 的证据不发查询: 模板替换后的 query 本身就是值。例如 `query: '$label_default_qps'` → 20。
平台默认值这类数字就这样进 match 和 PR 里的证据。

### op `set-load`

模板算不了数字。`fix.op: set-load` 的 `fields` 写两个证据的名字:

```yaml
fix: { plugin: api-factory, op: set-load, file: $label_design_file, path: 负载,
       fields: { qps_evidence: qps_observed, p99_evidence: p99_observed } }
```

诊断时平台把这两个证据的值(3 位有效数字)写进 `fields.qps` 和 `fields.p99_seconds`,api-factory 修复插件再写成设计书的 `负载:`。

### `target`: 原因所在的对象

原因不在症状所在的对象上时(调用方的可用性消耗, 原因是被调用的 Service / 被缩到 0 的依赖), 写
`target: {kind: Service, name: $label_…}`(模板展开, namespace 默认是症状的)。诊断里记成 `diagnosis.target`, 报告写
「原因所在的对象」——只出报告时下游也看得到, 不只是症状的服务。名字展开成 `none` 时不记。

### 平台的事实做修法: `resync`

`drift-resync` 的修法是 gitops 插件的 `resync`(`fields: {kind, name}`): 字段值只从 kube_state 的漂移标签来
(`$label_remedy_k8s_drift_kind` / `_name`), 不写死对象。`resync` / `revert` 只由平台提出, 不在 AI 的白名单里。

### `knowledge`: 知识条目的信封(可选)

规则也是知识库的条目(设计书 §7.6)。文件里每条规则前面可以写一个 `knowledge/v1` 信封,描述这个条目,不参与求值:

```yaml
knowledge:
  schema: knowledge/v1
  id: hotspot-row-lock        # 必须等于规则的 id
  kind: rule
  version: 1                  # 正文改一次加 1
  status: active              # active 下结论 / shadow 只记录 / demoted 不求值
  provenance: {by: human}     # human / model / cases;可加 ref
  owner: maintainers
  family: hotspot             # 故障家族;不写 = 规则的类别
  screening: {}
  history: []
```

不写信封 = 正式、版本 1、人写(使用方仓库里没有信封的旧规则照常可用)。信封写错(编号不等、状态不认识、多了字段)是加载错误。

学来的候选(`remedy learn --verified-only` 产出)是 `status: shadow`、`provenance: {by: model, ref: <模型>, incidents: [<来源事件>…]}`;`remedy knowledge screen` 把胸腺筛选的结果写进 `screening`(result、reasons、policy、corpus 和各项计数)并加一行 `history`。阈值在 remedy.yaml 的 `knowledge_policy`(设计书 §7.6)。

### priority

两条规则的 `when` 有重叠、priority 又相同,`remedy rule lint` 会报出来;运行时两条同时命中也会报错(不会随便挑一条)。

## 2. 案例文件(`testdata/cases/*.json`)

案例 = 一个症状 + 当时每个证据查询的结果快照,离线回放,不需要真实环境。

```json
{
  "schema": "case/v1",
  "id": "hotspot-high-cpu",
  "note": "近似热点但 CPU 已经打满: 不能断定是行锁",
  "symptom": { "schema": "symptom/v1", "id": "hotspot-high-cpu", "kind": "latency-burn",
               "target": { "kind": "factory-api", "api": "inventory.adjust-stock", "labels": { "...": "..." } } },
  "recorded": {
    "cpu_ratio": { "source": "prometheus", "query": "max(sum by (pod) (...))", "value": 0.95 }
  },
  "expect": { "no_match": true }
}
```

- `recorded` 的键是证据名。写了 `query` 就必须和规则模板替换后的 query **完全一致**: 规则的查询改了,案例会报
  「recorded query … differs」,提醒你重新录。键也可以是 query 字符串本身(给 AI 诊断的回放用)。
- 症状适用的**每一条**规则的证据都要录(literal 除外)。没录的查询是错误,不会当成没有值。
  想表示「查询没有结果」,写这个键但不写 `value`。
- `expect` 写 `rule`(+ 可选的 `category` / `layer`)或者 `no_match: true`,只能二选一。

**不命中案例要选「差一点」的**: 例如热点但 CPU 很高、只有一个探测地点失败、计数器已经不涨了。
覆盖检查要求: 每条规则至少有一个案例里它**适用、求值了、没命中**。

## 3. 命令

```sh
remedy rule lint [--rules rules]                                  # 校验 + priority 冲突
remedy rule test [--rules rules] [--cases testdata/cases]         # 回放全部案例 + 覆盖检查
remedy diagnose --case testdata/cases/hotspot-row-lock-flash-sale.json [--rules rules]
                                                                  # stdout: diagnosis/v1 JSON; stderr: 中文摘要
```

`go test ./...` 里也跑同样的检查(`internal/diagnose/cases_test.go`)。
