# remedy-platform 设计书 v0.1（草案）

> 一句话：**系统上线时是对的；跑久了出现症状时，自动完成「找原因 → 提出修法（PR）→ 验证上线 → 确认真的修好了」，并把每一次的经验沉淀成可测试的规则。**

状态：v0.1，实验性（2026-12-03 公开）。各节标注了实现日期；§13 的 5 项已于 2026-11-30 决定。任何使用方的环境、数据、规则实例都不进本仓库。

---

## 0. 设计原则（与 slo-platform / security-platform / docs-platform / handover-platform 共用）

1. **通用核心**：核心只懂「症状 → 诊断 → 提案 → 效果确认」这个闭环，不懂任何具体系统。
2. **环境插件**：症状从哪来（Prometheus、Alertmanager、日志、追踪）、上下文从哪取（部署历史、API 清单）、修法写到哪（api-factory 的设计书、GitOps 仓库、issue），全部是插件。
3. **版本化契约**：部件之间只通过带 `schema` 版本的契约连接（`symptom/v1`、`diagnosis/v1`、`proposal/v1`、`outcome/v1`、`case/v1`）。v1 之内只做加法（可选字段、新的枚举值），每次加法把契约的 minor 版本（`contract.ContractVersion`，各 schema 的 `$comment`，当前 1.5）加一并写进 CHANGELOG；读的一方忽略不认识的字段，**不认识的 `outcome.state` 一律当作「未解决」**（不关事件、不算修法有效）。其他改动是新的 schema 版本（`/v2`），分两步引入。
4. **只读 + 只开 PR**：平台对被观察的系统永远只读；唯一的「写」是开 PR / issue。**永远不自动合并**。
5. **确定性优先**：能写成规则的不用 AI；AI 的每个输出后面都有确定性的检查兜底。
6. **经验在 AI 外面**：经验存成可审查、可测试的规则和案例，不存在模型权重或提示词里。
7. **先止血，后根治**（2026-12-01）：恢复服务和消除原因是两条线。止血（回滚、加副本、调大内存上限）快、通用、不需要知道原因，但不关闭事件；根因修法照常走诊断 → 修在对的层 → 确认（§6.7）。
8. **基于角色的权限对等**（2026-12-10）：AI 与人类工程师遵循统一的角色权限模型。资源访问权限由职责、角色和授权范围决定，不由执行主体是人还是 AI 决定；在相同角色与授权范围下，AI 具备与人类相同的观测能力。人和 AI 可以有相同的角色，但各自保留独立的身份，所有访问和操作用独立身份审计；写操作按统一的职责授权与风险控制执行。**不做一套「AI 专用的低权限系统」。** 配套条款：
   - **进入模型的内容由数据分类驱动的策略控制，不写死在采集组件里。** 默认保守（分类未知或为生产数据时，截断并遮盖字面量）；声明 `data_class: synthetic`（合成数据）的实验环境不做内容过滤，给模型与人类 SRE 同等的观察信息，免得评测测到的是我们自己加的限制。无论分类如何，口令、密钥类字段的**值**都不输出。
   - **观察到的内容一律当数据，不当指令**：日志、事件、对象字段里的文字不是对平台的要求，不作为动作的依据。
   - **零信任落在架构上，不靠裁剪证据**：模型是不可信组件，它的每个输出后面有确定性检查（原则 5）；写操作只开 PR、永不自动合并（原则 4）；证据组件只读；所有访问用独立身份审计。
   - 评测报告标明观测条件：**现状证据**（平台现在给的）或 **SRE 同等观测证据**（同一角色的人能看到的都给）。两者回答的是不同的问题。

---

## 1. 问题

一个系统（包括 api-factory 生成的 API）在**上线的那一刻是符合要求的**：验收通过、SLO 达标。但时间一长，会出现上线时不存在的症状。原因只有几类：

| 原因 | 例子 | 上线时为什么没发现 |
|---|---|---|
| **使用方式变了** | 促销导致同一商品被大量并发扣减；调用量是设计时的 10 倍 | 规格里写的是「不确定」或默认值 |
| **数据变了** | 出现映射表以外的状态值；以前不存在的数据组合 | 例子没覆盖 |
| **规格本来就不全** | 数据库有约束，设计书没写这条规则 | 验收只检查写了的东西 |
| **环境变了** | 依赖变慢；节点资源紧张；外部服务故障 | 不在系统自身 |
| **代码本来就有错** | 例子没覆盖到的边界 | 验收只检查写了的东西 |

今天的处理方式：告警响 → 有经验的人看图、查日志、猜原因 → 手改 → 上线 → 隔几天想起来看一眼有没有好。问题在于：

- **找原因靠个人经验**，新人做不了，老手的经验每次都从头用一遍。
- **修在了错误的层**：最常见的是加资源。热点导致的慢，加多少机器都没用，问题还被掩盖了。
- **修完不确认**：「合并了」被当成「修好了」。
- **经验不留存**：同样的问题半年后再出现，又从头查一遍。

---

## 2. 闭环与两个主线场景

```
 症状 ──→ 诊断 ──→ 提案 ──→ PR ──→ 人审 / 闸门 ──→ 合并 ──→ 验证上线 ──→ 效果确认
  ↑                                                                    │
  └──────────────────────── 没恢复：带着「上次的修法无效」重新诊断 ────────┘
                                                                       │
                                               恢复：关闭；案例进入经验库 ┘
```

每个事件有**两条线**（§6.7）：诊断同时给出「止血」（可选）和「根因修法」。有止血时先走止血：PR → 人合并 → 上线 → 短窗口确认 → `mitigated`（服务恢复，事件**不关闭**）→ 接着走根因修法（上面的闭环）。止血不受根因修复层的限制：根因在代码（L3）或平台修不了时，止血照样可以提。

```
 诊断 ─┬→ 止血 PR ─→ 合并 ─→ 短确认 ─┬→ mitigated / PR 被拒 ─→ 根因修法（用同一个诊断）
       │                              └→ 止血无效 ─→ 重新诊断（不再提第二个止血）
       └→（没有止血）根因修法
```

### 场景 A：库存扣减 API 变慢（api-factory 生成的系统）

| 步骤 | 发生什么 | 谁做 |
|---|---|---|
| 上线 | 11/1 发布。设计书 `同时抢: 不确定`，验收全部通过 | 工厂 |
| 症状 | 12/15 限时抢购，p99 80ms → 2s，SLO 错误预算消耗过快 | slo-platform 告警 → `symptom/v1` |
| 诊断 | 规则 `hotspot-row-lock` 命中：追踪显示时间在等行锁；`factory_hotkey_top_share{top="3"}` = 0.93；CPU 不高 → 原因 = 热点；修复层 = 规格 | 规则（不用 AI） |
| 提案 | 设计书 `同时抢: 是`；附证据；`verify`：7 天内写入 p99 < 500ms | 平台 + api-factory 修复插件 |
| PR | 改一行设计书 + 业务语言的说明（为什么、不改会怎样） | 平台；说明由 AI 起草 |
| 验证上线 | 工厂生成分桶实现 + 「并发不超卖」测试 → 验收 → 零流量启动 → 切换 | 工厂（现有流程） |
| 效果确认 | 7 天 p99 都 < 500ms → 关闭 | 平台 |

### 场景 B：计算结果错误（api-factory 的计算类 API）

| 步骤 | 发生什么 | 谁做 |
|---|---|---|
| 症状 | 用户反馈任务汇总的成功率显示 1.2；或输出约束（比率 ∈ [0,1]）被违反 | 输出约束检查 / 人工登记 |
| 诊断 | 取出那一次的记录（请求 + 读到的行），在当前代码上重放 → 复现 → 原因 = 逻辑错误；修复层 = 规格（加例子）+ 代码 | 平台（重放是确定的） |
| 提案 | 设计书「用例」加一条：输入 = 那一次的输入，结果 = `待确认`（附实际输出 1.2） | 平台 + 修复插件 |
| 人审 | **人填正确值**。`待确认` 未填时闸门不让合并 | 人 |
| 验证上线 | AI 修改计算函数，直到通过含新例子的验收 | 工厂（现有流程） |
| 效果确认 | 输出约束 7 天无违反 → 关闭。这个例子永远留在验收里 | 平台 |

### 补充场景 C：没有工厂的系统

ghost-stock（静态站点）外部探测失败率上升 → 诊断：GitHub Pages 自身故障（状态页 / 多个地点同时失败）→ **修复层 = 不修（外部原因）**：记录、不开 PR，恢复后关闭。
不是每个症状都该有 PR。「判断不需要修」也是诊断的正常输出。

### 补充场景 D：上线引起的回归（先止血）

| 步骤 | 发生什么 | 谁做 |
|---|---|---|
| 上线 | 09:00 api 的镜像从 `1111111` 换成 `8583a3a`（gitops 仓库的 promotion） | 人 / CI |
| 症状 | 09:04 可用性 SLO 开始消耗错误预算 | slo-platform 告警 |
| 上下文 | `recent_change`：容器 api 的镜像 09:00 换过，症状在上线后 4 分钟开始 | 上下文插件（kube-state-metrics，只读） |
| 诊断 | 规则 `deploy-regression-rollback`：镜像换过 + 30 分钟以内 + 告警还在响 → 原因 = 新版本的回归（L3）；止血 = 回滚 | 规则 |
| 止血 | PR：overlay 里 api 的 `newTag` `8583a3a → 1111111`（上一个版本取自 gitops 仓库历史，和平台的上线记录核对） | 平台 + gitops 修复插件 |
| 人审 | 合并（或关闭：拒绝理由记住，直接走根因） | 人 |
| 短确认 | 告警 15 分钟不响 → `mitigated`（2 小时内做不到 → 止血无效，重新诊断） | 平台 |
| 根因 | L3：不开 PR，报告 + issue 草稿「`8583a3a` 引入的回归，修好代码再上线」 | 人 |

---

## 3. 修复的层次

诊断的核心产出不只是「原因」，还有「**修在哪一层**」。越往上，经验复用得越广。

| 层 | 修什么 | 典型修复对象 | 复用范围 |
|---|---|---|---|
| L0 不修 | 外部原因 / 已知且接受 | 记录 | — |
| L1 资源与配置 | 副本、内存、连接池、超时 | GitOps 仓库（K8s manifest / Helm values） | 这一个服务 |
| L2 规格 | `负载`、`同时抢`、新例子、新规则、映射值 | api-factory 设计书 | 这一个 API，永久 |
| L3 代码 | 规格之外的实现错误 | issue + 失败的测试 | 这一处 |
| L4 工厂 / 模式 | 一类问题的通用解法（如「共享数量的读改写 → 分桶」） | api-factory 本身（issue，人做） | 所有 API |

规则：**能修在 L2 的不修在 L1**。例：p99 高但 CPU 不高、等锁集中 → L1（加资源）被规则明确排除。

**止血不是修复层**（§6.7）：回滚 / 加副本 / 调大内存上限本身是 L1 的 gitops 改动，但它不回答「修在哪」，所以根因在 L2、L3、L4 时都可以先止血（L0 外部原因除外）。上面的规则对止血同样有效：诊断排除了 `L1-scale-out` / `L1-more-memory` 时，不用加副本 / 加内存止血。

---

## 4. 诊断

### 4.1 诊断规则目录（已知模式）

一条规则 = 「症状 + 证据条件 → 原因 + 修复层 + 修法模板 + 效果确认」。规则是 YAML，进 Git，有测试。

```yaml
schema: rule/v1
id: hotspot-row-lock
when:                                   # 对哪种症状生效
  symptom: latency-burn                 # slo-platform 的 SLO 类型
  target_kind: factory-api              # 由上下文插件判断
evidence:                               # 全部用只读查询取得；平台执行，不是 AI 执行
  top3_share:  'max_over_time(factory_hotkey_top_share{api="$api",top="3"}[1h])'
  window_full: 'factory_hotkey_window_writes{api="$api"}'
  cpu_ratio:   '<context: 该服务 CPU 使用率 / limit>'
match: top3_share >= 0.8 and window_full >= 1000 and cpu_ratio < 0.7
cause: 同一行被大量并发更新，请求在等行锁（热点）
layer: L2
excludes: [L1-scale-out]                # 明确排除的错误修法，写进 PR 说明
fix:
  plugin: api-factory
  op: set
  path: 同时抢
  value: 是
verify:
  query: 'histogram_quantile(0.99, rate(factory_hotkey_write_seconds_bucket{api="$api"}[1h]))'
  expect: '< 0.5'
  within: 7d
```

**规则的测试**用录下来的案例（`case/v1`：当时各条证据查询的结果快照）离线运行，不需要真实环境。每条规则至少一个命中案例、一个不命中案例。

v0.1 的初始规则（信号在 api-factory runtime 里都已存在）：

| 规则 | 信号 | 原因 | 层 |
|---|---|---|---|
| `hotspot-row-lock` | `factory_hotkey_top_share`、写入 p99 | 热点 | L2 `同时抢: 是` |
| `hotspot-never-skewed` | 同上，长期不偏斜且已是 `是` | 分桶多余 | L2 `同时抢: 否`（降复杂度） |
| `load-beyond-default` | `rpc_requests_total`、`rpc_request_duration_seconds` 持续偏离平台默认 | 规格的负载假设不对 | L2 `负载:` |
| `domain-value-unknown` | `data_anomaly_total` | 数据里出现映射表以外的值 | L2 映射加值 **或** 数据问题（人选） |
| `write-rule-missing` | `write_rejected_total` | 数据库有约束，设计书没写这条规则 | L2 加规则 |
| `external-dependency` | 多地点同时失败 + 依赖状态页 | 外部原因 | L0 |
| `deploy-regression-rollback`（2026-12-01） | 最近变更上下文（镜像在症状前 30 分钟内换过）+ 告警还在响 | 上线引起的回归 | L3（issue 草稿）；**止血 = 回滚**（§6.7） |
| `traffic-spike-scale-out`（2026-12-02） | signals 上下文：请求量 ≥ 平时最高值的 3 倍 + CPU 饱和（限流 > 10% 或用量 > 上限 80%） | 流量高峰 | L1 `set-replicas`（§6.13） |
| `probe-liveness-wrong-path`（2026-12-02） | signals 上下文：存活探针失败、就绪探针成功 + workload_spec：存活路径 ≠ 同端口就绪路径 | 存活探针配置错 | L1 `set-probe`（§6.13） |
| `pod-unschedulable` / `pod-create-quota`（2026-12-03） | kube_state 上下文：调度器给出已知原因的 Pending pod / 建 pod 被 ResourceQuota 拒绝 | 调度不了 | L1 人工（`manual`，§6.14） |
| `service-misrouted`（2026-12-03） | kube_state：不久前改过的 Service 选不到同名 workload 的 Ready pod / targetPort 指错 | Service 定义错 | L1 人工（§6.14） |
| `drift-resync`（2026-12-03） | kube_state 的漂移检查：正好一个对象在症状前不久被集群外改得和 gitops 仓库声明的不一样，告警还在响 | 集群外的改动（`config_drift`） | L1 `resync`（§6.16） |
| `traffic-spike-hpa-max`（2026-12-03） | signals 的流量 + CPU 饱和 + kube_state：HPA 到 maxReplicas 还想扩 | 流量高峰、HPA 上限 | L1 人工调 maxReplicas（§6.14） |

### 4.2 AI 诊断（未知模式）

规则全部不命中时，才交给 AI。

- **输入**：症状、上下文（最近的部署和设计书变更、API 清单、拓扑）、可用的只读工具清单。
- **工具**：只有只读查询（PromQL、日志查询、追踪查询、读仓库）。**没有任何写工具。**
- **输出**：结构化的 `diagnosis/v1`：若干假设，每个假设附「证据 = 查询 + 期望看到的结果」，以及结论、修复层、置信度。
- **证据复核**：平台把 AI 给的每条证据查询**重新执行一遍**，结果和 AI 声称的对不上 → 该假设作废。没有可复核证据的结论一律不采纳。
- **输出的去向**：
  - 修复层是 L0 / L1 / L2，且该类别的准确率达标（**≥ 90%，样本 ≥ 20**，定义见 §5）→ 生成提案、开 PR；
  - 否则 → 只出「诊断报告」（issue / 通知），由人决定。

- **告警规则本身是上下文**（2026-12-01）：告警只带标签，它判断的是什么写在规则里。上下文插件 `alertrule` 只读地取 `GET /api/v1/rules`（缓存 5 分钟），按告警名和规则的静态标签找出可能触发它的规则（多条时按表达式里出现的告警标签值多少排序，最多 3 条），作为单独的文档 `alert_rule` 交给 AI。Prometheus 的查询说明告诉模型从规则表达式开始；`absent(<selector>)` 类告警要逐个去掉标签，分清「没抓到」「标签变了」「从来没有请求，所以带标签的计数器还不存在」。起因：一个 report-only 实例试运行第一天，6 个 SLOMetricAbsent 有 5 个没有结论——模型猜不到 SLI 是哪个指标。
- **查询语言跟着来源走**（2026-12-01）：提示里的 QUERY LANGUAGE 由允许查询的来源自己提供（`ai.QueryHelp` / `ai.QueryExamples`，按类型断言，不改 port）。评测用的 bundle 来源保持原文（golden 测试）；Prometheus 来源说明：只有即时查询、按诊断开始的时刻执行（2026-12-03 起，见下面「证据的时刻」；之前是事件开始时刻）、结果取所有序列的最大值（另列出前几条序列和标签，AI 专用）、kube-state-metrics / cAdvisor 的常用写法，以及「每条声明都必须是平台能原样重跑的查询」。查询长度有上限，每次诊断的查询数有上限（`max_queries`）。
- **证据的时刻**（2026-12-03）：之前 AI 的每条查询和复核都在告警开始的时刻（`starts_at`）求值。pod-not-ready 这类告警在新 pod 创建后 8–12 秒就开始，那时故障还没表现出来：readiness 探针失败计数还是 0、init container 只重启过 1 次。回放消融（同一份 fixture 只把时刻改成 live 诊断的时刻）：Sonnet 在探针 / init 两题上 0/4 → 3/4（readiness 两次都开出期望的 set-probe PR），qwen 1/4 → 2/4。
  - **评估时刻** `remedy.eval_at`（symptom 的注解，RFC3339）：服务端**开始诊断时**写入（上下文之前，所以上下文也能用），重新诊断（not-effective / mitigated 之后）一律重新写。AI 的查询和声明默认在这个时刻求值；一条查询或声明可以写 `"at":"start"` 在告警开始时刻求值——**关于变化的声明**（「告警开始以来重启在增加」）写成同一个表达式的两条声明，一条 `"at":"start"`、一条不带。声明的 `evidence.at` 记实际的时刻，复核用同一个时刻。没有评估时刻时（离线案例、评测 bundle）一切照旧在开始时刻。回放里 gemma4:12b 把 `at start` 写进了表达式本身（PromQL 报错，复核失败）：表达式末尾的 `at start` / `@start` / `at:"start"` 现在被剥离并当作 `"at"`（PromQL 自己的 `@ start()` 带括号，不动），提示也写明 `"at"` 是 `expr` 旁边的 JSON 字段。
  - **回放确定性**：送进来时已经带 `eval_at` 的症状（回放、手工症状）由服务端标 `remedy.eval_pinned`，第一次诊断沿用那个时刻；回放的 runner 给 fixture 的症状写上 live 的时刻（新 fixture 的症状自带 live 写的 `eval_at`；旧 fixture 用 live 诊断的时刻），代理也把没带时间的查询钉在同一时刻——每次回放看到同一个瞬间。
  - **上下文**：`signals` 的探针结果在症状开始前的窗口里一次失败都没有时，再查评估时刻之前的窗口，那里有失败就用它（文本写明「诊断时」）；开始时已经有失败的保持不变（规则 probe-liveness-wrong-path 的证据不变）。规则的证据本来就不带时间（live = 现在，回放 = 钉住的时刻）。
- **「没有数据」的两种类别**（2026-12-01）：词表加 `no_traffic`（L0：目标收不到请求，按请求计算的 SLI 没有数据；不是目标的故障，要改的话是 SLO / 路由定义或调用方；带标签的计数器第一次请求之后才出现，重启后到下一次请求之前又消失）和 `observability_gap`（L2：目标不导出 / 不再导出 SLO 或告警期待的指标——埋点缺失、改名、抓取配置错）。两者的描述里写了怎么区分：`up`、`scrape_samples_scraped`、同一指标的其他路由在不在、**调用方的出站指标**（调用量 ≈ 0 → no_traffic；调用量 > 0 而目标的序列仍然没有 → observability_gap）。Prometheus 查询说明的 absent() 拆解也加了「下结论前先查调用方」。起因：一个 report-only 实例 12-01 的 6 个 SLOMetricAbsent（storefront api，`route="GET /products"`）真因是 11-25 api 重启后再没有请求打到这个路由，计数器序列没再出现；qwen 硬套成 rule-gap，sonnet 老实地说 unknown（0.3–0.45）并列出「没流量 vs 没埋点」，但 16 次查询用完了还没查调用方。
  - **没有做成规则**：目标这一侧分不开两者——api 的 /metrics 只有带标签的计数器时，「重启后没流量」和「重启后埋点坏了」都是 `up == 1`、该指标所有路由都没有、`scrape_samples_scraped` 一样；「序列消失之前计数器就不涨」也不成立（真实数据里消失前是 13 万多，之前一直有流量）。真正区分的是调用方的出站指标，它的名字因应用而异，规则模板也拿不到告警表达式里的选择器（只有标签）。所以留给 AI；以后如果上下文能给出「调用关系 + 调用方的出站指标名」，再写规则。
- **升级到第二个模型**（`ai.escalate`，2026-12-01）：主模型（如本地 qwen）先诊断；结果属于 `when` 时，同一个症状交给升级模型（如 claude-sonnet-5-5，经 claude CLI，记费用），**用升级模型的诊断**。`when`：
  - `no_conclusion`：没有通过复核的结论（放弃、轮数 / 查询用完、每次都没通过复核），或主模型调用失败（上下文取消不算）；
  - `recheck_failed`：主模型为所选假设写过复核不成立的声明（哪怕修改后通过了）——说了没看到的东西；
  - `unknown`：结论类别是 `unknown`；
  - `low_confidence`：自报置信度低于 `min_confidence`（默认 0.5）。
  
  升级模型的诊断照常逐条复核，照常过准确率闸门，`diagnosis.model` / `outcome.model` 记升级模型的 id，**样本按模型分开**（§5）。每个模型有自己的每日额度（`ai.max_per_day` / `ai.escalate.max_per_day`）、预算（`budget`，美元，每个进程）和查询上限（`ai.max_queries` 默认 16，`ai.escalate.max_queries` 默认 24）。升级额度 / 预算用完或升级模型调用失败 → 用主模型的诊断，报告写明原因。只出报告模式的 Markdown 报告有「升级到第二个模型」一节：主模型的结论、为什么升级、升级模型的结论、各自和合计费用；`.ai.json` 里 `escalation.primary` 是主模型的完整记录。
  - **数据规则**：升级会把事件数据（告警标签、查询结果）发给升级模型。升级模型不是本地的（没写 `local: true`；claude CLI 永远不是本地）时，配置必须写 `cloud_ok: true` 和 `max_per_day`，否则拒绝启动。**不能离开环境的数据（业务 / 客户数据）永远不发给云端模型**——只有数据允许外发的环境（个人集群、测试环境）才打开 `cloud_ok`（§9）。

- **位置词表的版本**（remedy.yaml `vocab`，`internal/decide/vocab.go`；默认关，关时提示词、解析和每个决定与以前逐字节相同）：
  - 不写 / `v1`：现在的 17 个位置（`decide.Wheres`，`contracts/diagnosis.schema.json` 的 `where` 列出全部版本的值）。
  - `v0.2`（2026-12-13，#158，词表契约 v0.2）：加位置 `admission`（准入 webhook / 准入策略 / PodSecurity 拒绝创建或更新对象）、结论字段 `culprit_object`（`<Kind>/<namespace>/<name>`，集群级对象 namespace 写 `-`）、约束类对象不算 `stray_object`、平台与评分器共用一张漂移推位置表（`decide.WhereOfDriftV2`）。
  - `v0.3`（2026-12-14）：`v0.2` 的全部，再在 `admission` 之后加位置 `node_component`：工作负载依赖的 Kubernetes 系统组件坏了或异常——节点上的 kubelet、容器运行时、kube-proxy、CNI 代理，控制面的调度器、控制器管理器等。从工作负载看：pod Pending 却完全没有调度事件、pod 分到节点却起不来、某个节点上的 pod 访问不到 Service、节点 NotReady。提示词写明与邻居的区别：调度器在工作、说得出放不下的原因（污点、选择器、亲和、容量、配额）→ `scheduling`；NetworkPolicy 或 Service 的选择器 / 端口挡住流量 → `network`；节点健康而下游服务 / 中间件本身故障 → `dependency`；容器在健康节点上起来、因自己的配置失败 → `startup_config`。它是集群级的位置：Decide 只出报告（`humanWheres`，没有自动修法），`out_of_band` 来源不需要漂移证据（`driftBlind`），和 `admission` 一样。`culprit_object` 写 `Node/-/<节点>`，组件是 pod / 静态 pod 时写组件自己的对象（`Pod/kube-system/<名字>`）。漂移推位置表不产出它（漂移比较的是工作负载的字段，不比较节点组件）。
  - `action_policy.allow` 的 `where` 按最新词表检查（同一份 allow-list 开关都能用；词表里没有的位置的规则永远不匹配）。`remedy taxonomy expect -vocab v0.2|v0.3`、zoo 的 `ZOO_VOCAB=v0.2|v0.3` 用同样的版本。
- **领域诊断**（`domain:`，2026-12-14；2026-12-15 起配置了模型就默认开，`domain: {enabled: false}` 关）：模型开始前确定性地分诊出领域，只给这次运行加上分到的领域的专家（提示一节、词表、相近故障清单）。见 §6.32。


### 4.3 经验迁移：从 AI 到规则

> 同一种未知模式被 AI 诊断（并被人确认）了 3 次 → AI 起草一条新规则，附这 3 个案例作为测试 → 人审 → 合并进规则目录 → 以后走规则。

**AI 负责发现经验，规则负责保存经验。** 运行时间越长，走 AI 的比例越低，系统越便宜、越稳定、越可预测。

**只从真修好的案例里学（`remedy learn --verified-only`，2026-12-13，默认关）**：人确认"诊断对"不等于"修法去掉了原因"。告警消失可能是修错了地方、次生告警停了；修法换掉了 pod 也可能把故障顺带带走（`outcome.cure: rollout`）。打开后，一个案例只有在已修好、并且原因检查成立（`verified` 含 `cause`、`cure` 不是 `rollout`）时才计数，其余的在说明里单独列出"另有 N 个不算"。依据：自我改进的智能体会优先复用自己高估的错误经验，错误经由经验库放大而不是被平均掉（"回声差距"）；所以写进规则的经验，打分信号必须独立于模型和告警本身。

---

## 5. AI 的位置

| 步骤 | AI 的作用 | 兜底 | 模型 |
|---|---|---|---|
| 监控症状 | 不用 | — | — |
| 诊断（已知） | 不用 | — | — |
| 诊断（未知） | 调查、列假设、找证据 | 平台复核证据；准确率不达标的类别只出报告（按模型分开） | **强模型**（诊断错 = 往错的方向修）；或本地模型 + 拿不准时升级到强模型（§4.2 `ai.escalate`） |
| 写修法 | 设计书改动草稿、例子说明、业务语言的规则；无工厂系统的配置改动 / 失败测试 | 验收 + 人审 | 可用较便宜的模型 |
| 改代码 | 工厂现有角色（只写纯函数） | 编译 + 验收 + 变异测试 | 工厂配置 |
| PR 说明 | 用业务语言解释 | 人审 | 较便宜的模型 |
| 验证上线 / 效果确认 | 不用 | — | — |
| 经验迁移 | 起草新规则 | 人审 + 案例测试 | 强模型 |

**AI 永远不做**：决定合并、填例子的正确值、修改 SLO 目标、任何不可逆操作。

**准确率要先测再信（门槛 90%，⚖️ 2026-11-30 决定）**：
- **定义**：按诊断类别（症状类型 × 修复层）分别计算；AI 的样本还按**做出诊断的模型**分开（`outcome.model`，2026-12-01）：升级模型（§4.2）只接手主模型拿不准的事件，它的准确率和主模型的不能混算——主模型的 20 个样本不会给升级模型放行，反之亦然。12-01 之前写的 outcome 没有 `model`，只在不分模型的统计里算（需要的话手工补上 `model`）。准确 = 诊断被人确认、且（开了 PR 的）合并后效果确认为 `resolved`。分母包括只出报告的诊断（人事后标注对 / 错）。
- **门槛**：最近 30 个样本中准确率 ≥ 90%，且样本 ≥ 20，该类别才允许 AI 直接开 PR；否则只出报告。
- **自动降级**：已开放的类别跌破 90% → 自动退回只出报告，并通知。
- 注意：20 个样本里错 2 个就是 90%，但真实准确率的置信下限只有 70% 左右。样本少时 90% 只是「没发现明显问题」，不是保证；这也是永远不自动合并的原因之一。
- 上线前：用已有的 SRE 评测集和 faultlab 题目测诊断准确率（按类别）。
- 上线后：记录每个类别的提案被采纳 / 被拒绝 / 合并后效果确认失败的比例（和 docs-platform 的精确率流水同一种做法）。

**止血的闸门**（§6.7）：AI 提出的止血按**止血操作**（`gitops/rollback`、`gitops/scale-out`、`gitops/set-resources`）单独计算准确率，门槛和样本数同上（≥ 90%，样本 ≥ 20，最近 30 个）。准确 = 人标注 correct，且（开了 PR 的）确认结果是 `mitigated`。止血的样本不计入根因类别的准确率，反之亦然。规则提出的止血不过闸门（和规则诊断一样靠案例测试）。

**冷启动**（`gate.cold_start`，别名 `safety_policy.accuracy_gate.cold_start`，2026-12-17 用户决定，默认关，登记为未验证到 2027-01-31；`internal/server/coldstart.go`、`internal/propose/coldstart.go`、`internal/gate/coldstart.go`）：刚装好的实例账本是空的，闸门对所有模型结论都说"样本不够"，平台永远不动手、永远没有样本。打开后：闸门**只因为样本不够**（不是准确率低、不是已降级——有记录说它差就不给第二次机会；按模型分开时样本不够、但不分模型的记录说低或已降级的也不给）而拦下的模型结论，如果修法是**撤销平台自己查到的那次仓库提交**（目标的 `remedy_change_gitops = 1`、`remedy_repo_commit` 是提交号；不是改道到上游 workload 的撤销）、没有要人填的字段、是这个事件的第一次尝试，就开一个**低信任草稿 PR**：标题前缀"〔低信任: 这个类别还没有记录〕"，正文第一段请人当建议审。之后内核的安全闸口（操作表、白名单、重复上限）、按操作的精度、每仓库每天最多 1 个冷启动 PR 照旧生效；只开草稿（平台开不了草稿就只出报告）；永不自动合并。需要 `ai` 一节、`ledger.repo`、`action_policy.revert_only_cause`，不能和 `gate.lab_bypass` 一起开。**标签**：人合并 + 上线后验证 `resolved` 且 `verified` 有 `cause` → `human: correct`、`label_source: merge`；合并后 `not-effective` / `regressed` → `incorrect`（merge）；关闭时写了"诊断错 / 修法错"（日文、英文同义）→ `incorrect`、`label_source: reject`；关闭没写理由、resolved 但没有原因检查 → 不是样本。**抽查**：每个类别每 5 个合并标签里第 5 个不代填（`label_source: audit`，`merge_verdict` 记合并本身的结论），人必须在 `human` 里选对 / 错；抽查和合并结论的不一致率 > 10% 时，这个类别的合并标签全部不算样本。**零信任**：结果加 `data_class`（记录它的实例的数据分类）和 `gate_bypassed`（这次诊断是实验室旁路放行的），打开冷启动的实例的闸门只算 `data_class` 和自己相同、且没有旁路的结果（没有 `data_class` 的旧结果来历不明，也不算）。正式闸门的数学（20 / 30 / 90%，按模型）不变。`gate.lab_bypass` 开着时也写这两个字段（只限实验环境）。`remedy replay` 在配置打开冷启动时，闸门决定的种类按"刚装好的实例"（空账本）判断，用来离线数哪些事件会变成冷启动 PR。

**按操作的精度**（`gate.op_precision`，2026-12-02）：和「诊断对不对」分开，统计**每种操作**（`gitops/set-resources`、`gitops/rollback`……，根因和止血分开）上线后见效的比例：根因 `resolved`、止血 `mitigated` 算见效，`not-effective` 不算（确认里带上触发信号的检查，§6.3）。最近 `window`（默认 20）次里样本 ≥ `min_samples`（5）且精度 < `threshold`（0.5）→ 这个操作对**所有诊断者（包括规则）**降为只出报告——操作本身在这里不起作用，诊断再准也没用。不受 `lab_bypass` 影响。

**费用**（2026-12-02）：每次模型调用记一条 `AICall`（时刻、模型、用途 diagnose / escalate / revise、输入输出 tokens、美元、秒数；claude CLI 的 JSON 和 `eval/ollama-model.py` 的 stderr 都给 tokens）。`diagnosis.cost` = 这次诊断的调用，`outcome.cost` = 这个事件到目前为止所有的调用（重新诊断、升级、插件拒绝后的修改都累计）。`ai.max_per_day`、`ai.budget_per_day` 和升级模型的 `max_per_day` / `budget_per_day` 按 **UTC 当天的调用**计：本状态库里进行中的事件 + 经验库里已关闭事件的 outcome（任何进程写的），所以一次次的 `remedy once` 不会每次从零开始。升级模型的日预算是硬上限：剩下的不到 `reserve`（默认 $0.5）就不升级，升级时把模型的进程预算设成当天剩下的额度。

**模型选择的依据**（api-factory 的实测）：审查没有闸门兜底，本地模型审查 10 个 API 挡下的 8 个 blocker 全是误报 → 只用强模型；实现有编译和验收兜底 → 可以用便宜模型。原则：**输出后面有没有确定性的兜底，决定能用多便宜的模型。**

---

## 6. 提案、PR 与效果确认

### 6.1 提案 `proposal/v1`

```yaml
schema: proposal/v1
id: hotspot-row-lock/inventory.consume-stock/2f9a   # 稳定指纹：同一件事永远同一个 id
incident: inc-20261215-0003
diagnosis: { by: rule, rule: hotspot-row-lock }     # 或 { by: ai, model: ..., confidence: ... }
target: { plugin: api-factory, api: inventory.consume-stock }
evidence:                                           # 只放聚合值
  - { name: top3_share, query: '...', window: 1h, value: 0.93 }
  - { name: cpu_ratio, value: 0.31 }
change:                                             # 结构化修改，由修复插件落地
  file: design/inventory/ConsumeStock.yaml
  op: set
  path: 同时抢
  value: 是
excluded_fixes: [L1-scale-out]
needs_human: []                                     # 场景 B 会是 [结果]
verify: { query: '...', expect: '< 0.5', within: 7d }
```

### 6.2 PR 的规则

- 一个提案一个 PR，分支 `remedy/<id>`。PR 说明固定四段：**发生了什么 / 为什么是这个原因（证据）/ 为什么修在这一层（排除了哪些修法）/ 合并后怎么确认修好了**。
- **去重**：同一 id 的 PR 还开着 → 只更新证据评论。
- **被拒绝**：PR 被关闭 → 拒绝理由记入经验库，证据没有显著变化前不再提（「这里本来就这样」也是经验）。
- **限流**：每个目标每天最多 N 个 PR。
- 提案 PR 没有任何特权：走目标仓库现有的审查、闸门、验收、部署。

### 6.3 效果确认 `outcome/v1`

合并并上线后，平台按 `verify` 查询：
- 达标 → `resolved`，在 PR 下评论确认，案例进经验库；
- `within` 期限内未达标 → `not-effective`，重新进入诊断，并带上「上次的修法 X 无效」作为输入。

**只看症状会把错的修法判成修好了**（2026-12-01 补充）。例子：内存泄漏被诊断成「limit 太小」，limit 调大后 OOM 只是推迟；确认窗口比「下一次 OOM」短，就会判 `resolved`，错的修法进经验库。所以：

- `verify.cause`（可选）：**原因信号**，例如泄漏看堆的增长速度。`resolved` 要求症状和原因信号都连续成立 `hold`；症状没了但原因信号还在 → **`mitigated`（止血）**，重新诊断。原因信号在几小时内就能看出来，不用等下一次 OOM，所以不需要再按斜率去拉长窗口。
- `verify.mitigation: true`：这个修法本来就只是止血（调大 limit 给泄漏争取时间）。最好的结果是 `mitigated`，永远不会 `resolved`；症状一稳定就重新诊断根因。止血是合格的第一步，但不能关闭事件。止血轨道（§6.7）的提案一律是 `mitigation: true`；区别在于 `mitigated` 之后：止血轨道**用原来的诊断**继续根因（症状已经被压住，重新诊断只会看到健康的系统），而作为 fix 的止血（旧的 memory_leak 规则写法）重新诊断。
- 重新诊断时带上**修法的详情**（`contract.PreviousFix`：改了什么、当时以为的原因、确认时观测到什么），AI 的提示里作为平台记录给出，要求它重新考虑类别、说明上次为什么没用。
- 已经试过的同一个修法（同一个 proposal id）不会再提。
- 每个事件最多试 `MaxAttempts`（默认 2）个修法，之后只出报告，交给人。每试一次都是一次真实的合并、上线和确认窗口，线上试错不是免费的。止血不占这个次数（它记在 `Tried` 里、不进 `PreviousFixes`），有自己的上限：每个事件 1 个。
- 规则检查：`within` 必须大于 `hold` + 查询自身的时间窗，否则永远确认不了。
- **触发信号的事后检查**（`verify.trigger: true`，2026-12-02）：由告警触发的事件，`resolved` / `mitigated` 还要求**触发它的那条告警**已经不响（`ALERTS{alertname, namespace, slo, 目标 workload 的 pod}`）。确认查询成立但触发告警还在 → 修法作用在别的东西上；到期限 → `not-effective`。这个结果也是下面「按操作的精度」的样本。

- **同一 workload 的其他症状**（`verify.workload_health`，2026-12-03）：只看触发告警也会把错的修法判成修好。动物园 12-03 run-1（memory-limit-too-low，limits.memory 4Mi）：先响的是 worker 的 CPUThrottlingHigh，AI 提了 CPU 的修法，合并后这条告警停了 → `resolved`；同一个容器的内存崩溃循环一直在（KubePodCrashLooping 要持续 15 分钟才响，在确认窗口里根本没响）。所以 Kubernetes workload 的根因修法要 `resolved`，除了确认查询和触发告警，还要求这个 workload **健康**（`internal/verify/health.go`，kube-state-metrics + ALERTS，只按 Kubernetes 语义）：
  - 修法上线以来没有容器重启（回看窗口 `health_window` 默认 5m，不早于上线时刻——上线之前的重启正是修法要修的）；上次退出是 OOMKilled 时写进说明；
  - 没有容器停在失败的等待状态（CrashLoopBackOff、CreateContainerConfigError、ImagePullBackOff 等）；
  - 这个 workload 的 pod（按 Deployment / StatefulSet / DaemonSet 的 pod 命名规则匹配，`api` 不会匹配 `api-gateway-…`）或它本身（`deployment=` 等标签）没有其他告警在响（触发告警自己、Watchdog、severity none 除外）。
  - 没有数据 = 健康（没装导出器不是症状）。查询出错 → 这一轮既不算成立也不算不成立。
  - **结果**：任何一项不健康 → 不 `resolved`（只是推迟：上线时的一次重启过了窗口就不算了）。触发症状已经连续 `hold` 消失、而不健康也持续了 `hold` → **`mitigated`（部分修好）**，说明里列出看到的症状；事件重新诊断（和其他不是止血轨道的 mitigated 一样：修法记进 `PreviousFixes` 占一次尝试，`Tried` 的 observed 带着这些症状给 AI）。期限到时触发症状消失但 workload 不健康 → 同样是部分修好，不是 not-effective。止血轨道不查（它最好的结果本来就是 mitigated，之后接着根因）。
  - **为什么不是「按 workload 把告警合成一个事件」**：同一 workload 的另一个症状常常在确认窗口里根本不告警（上面的 CrashLooping 要 15 分钟），合并告警救不了这一类；合并还会改变事件的身份、去重和按症状的准确率统计。确认时直接看 workload 的健康集合覆盖「已经告警」和「还没告警」两种情况，改动只在确认这一步。以后如果需要在诊断时就把同一 workload 的多个告警一起看，再在 intake 做分组。
  - `trigger: true` 时默认打开（`workload_health: false` 关闭）。
  - **告警本身是次生症状时**（run-1 的 CPUThrottlingHigh 是 4Mi 内存导致的崩溃循环的副作用，它没有配原因信号）：确认不依赖「触发告警有没有原因信号」——健康集合看的是 workload 本身，所以次生告警被一个错的修法消掉时，原发的症状（重启、等待状态）照样挡住 `resolved`。
- **结果里记下确认看了什么**（`outcome.verified`，2026-12-03）：`resolved` 时写成立的检查：`symptom`（确认查询）、`trigger`（触发告警停了）、`cause`（原因信号）、`workload_health`。回归 fixture 的 `verified-resolved` 标注（§6.10）只认**超出症状本身**的确认（`cause` 或 `workload_health`）；只看症状的确认不能当标准答案（一个错的修法消掉了次生告警也会「确认修好」）。
- **合并后的回退检测**（`verify.regression_watch`，2026-12-03，借鉴 STRATUS 的 Transactional No-Regression：μ 不升才提交，否则 undo）：确认期间，目标 namespace 里**从症状开始前 5 分钟到合并为止一直没有 pending / firing 过、现在在响**的告警（只看合并前一刻不够：原来故障的后果，例如调用方的 SLO 消耗，合并前已经 pending、合并后才到 `for:` 而 firing——那不是修法造成的）（按「告警名 + 关于谁」：SLO、workload（从 pod 名推，Kubernetes 生成名的字母表：没有元音、没有 0/1/3）、Job；所以 SLO 消耗告警也算）持续 `hold` → **`regressed`**：事件重新诊断（修法记进 `PreviousFixes`），平台另开一个事件提出**撤销这个修法**（`internal/server/regression.go`）。
  - **只有一个写者时才判**：确认窗口里同一 namespace 还有别的修法上线（另一个事件合并）时，新告警归属不明，不判回退（说明里写出来）。这和 TNR 的前提（写者互斥）是同一个理由。live 实测（qwen，12-03 夜）：traffic-spike 场景里 web 的内存修法和三个扩容修法几分钟内先后上线，高峰造成的 SLO 消耗告警被算成了内存修法的「回退」，提出了撤销——之后加了这条和「合并前 pending 过的不算」。
  - 排除：触发告警自己、Watchdog / InfoInhibitor / severity none；**事件自己的 workload 在上线前已经不健康**（上线前有它的告警，或上线前 10 分钟里有重启）时它的告警——那是修法没修到的原发症状（部分修好），不是修法造成的回退。
  - 撤销事件：来源 `regression-watch`，诊断者 = 平台（规则 `regression-watch`，证据是确认时自己的查询），类别 `bad_deployment`（L3：根因不由平台改），**撤销作为止血**（gitops 插件的 `revert`）——所以止血的所有闸门都照旧：一个 PR、按提案 id 去重、拒绝记忆、PR 上限、按操作的精度，永不自动合并；止血确认 = namespace 里在响的告警数回到上线前（`<= 上线前的个数`）。同一个被撤销的提案只开一次。
  - `revert`（`internal/fixer/gitops/revert.go`）：插件写的每一行都带 `# remedy: <提案 id>`，在检出的仓库历史里用这个标记找到那次提交（`git log -S`），`git revert --no-commit`——忠实地撤销那次改动的全部内容，再做渲染检查。没有历史（浅克隆）、多个候选提交、冲突、标记已经不在 → 拒绝（PR 说明 / 报告写明请人撤销哪个 PR）。只由平台提出，不在 AI 的白名单里。
  - `trigger: true` 时默认打开（`regression_watch: false` 关闭）。

`outcome` 的累计就是「**哪种症状用哪种修法真的有效**」的数据，用于评估规则和 AI 的准确率。

- **结果记下是哪条知识下的结论**（`outcome.entry`，2026-12-15，契约 1.3，§7.6 第 2 步）：`<编号>@<版本>`，编号和 `remedy knowledge list` 打印的相同——规则的结论是规则 id，判断树的候选是 `diffdx:<树名>`。模型、人、评测的标准答案、作为代码的环节（`peer-diff`、`dep-localization`）、没有结论 → 不写这个字段。诊断（`diagnosis.entry`）和提案里的诊断引用（`proposal.diagnosis.entry`）带同一个值，结果从它们抄过来；共用诊断的事件（`source: correlated:…`）带领头事件的值，结果另带 `shared_from: <领头事件>`（契约 1.6），按条目统计时跳过它们（§7.6 第 4 步）。只是记录：没有任何决定读它。

### 6.4 事件的状态

```
open → diagnosing → diagnosed ─┬→ proposed → pr-open ─┬→ merged → verifying ─┬→ resolved
                               │                      └→ rejected            └→ not-effective → diagnosing
                               ├→ report-only（交给人；包括 2026-12-02 起「L1+ 的结论但没有能落地的修法」，立即关闭并出报告）
                               └→ no-fix（只有 L0）→ resolved（症状消失时）

止血轨道（proposal.track = mitigation，§6.7）走同样的 proposed → pr-open → merged → verifying，结束时：
  mitigated / rejected → diagnosed（同一个诊断，接着提根因修法）
  not-effective        → diagnosing（重新诊断，不再提止血）
```

有止血可提时，根因单独看会是 report-only（L3、闸门不放行）或 no-fix（没有 fix）的事件也先进 `diagnosed`；止血结束后根因再按原来的规则落到 report-only / PR。

**终态必须到得了**（2026-12-02，故障动物园发现：5 次运行里有 L1 结论一直停在 no-fix、修复插件拒绝后每轮重试直到超时）：
- 结论是 L1 及以上、却没有平台能落地的修法（也没有可提的止血）→ 立即 `report-only` 关闭，outcome 写明「需要修改但没有能落地的修法，交给人」。`no-fix` 只给 L0（「不用修」），它在症状消失时关闭。
- **修复插件拒绝是这个修法的终态**（`propose.Refusal`，不再当成「插件故障」每轮重试）。AI 的诊断有**一次**修改机会：平台把拒绝理由交回模型（`ai.Diagnoser.Revise`，一次调用），模型只能给**同一个操作**的新参数（例：插件一次最多 10 倍，4Mi → 40Mi，确认后再下一步）；改过的修法照常检查、开 PR。再被拒、或者是规则的修法 → 止血变成只出报告、根因继续；根因修法 → 事件 `report-only` 关闭，交给人。forge / 插件进程本身的故障仍然下一轮重试。

### 6.5 只出报告模式（report-only，2026-12-01）

接入一个真实系统的第一个月用 `mode: report-only`：收症状 → 诊断（规则 + AI）→ 记录，**不构建也不调用**提案、修复插件和 forge（不开 PR、不写评论）。每个诊断过的事件在 `reports/<日期>/<事件>.md` 写一份中文报告：症状、规则还是 AI、结论和每条证据的复核结果、**如果不是只出报告模式会提什么修法**（有止血时先写「第一步：止血」——操作、理由、止血闸门、确认条件——和最近变更的记录，再写「第二步：根因修法」；FixSpec 原文、排除的修法、效果确认）、准确率闸门的判断、AI 查过什么（另存 `.ai.json`）。经验库（只允许本地 git 路径）里记 `outcome/v1 report-only`，人事后标注 `human: correct | incorrect`，攒够样本后准确率闸门才可能放行。症状消失时事件关闭（不再写第二个 outcome）。

**诊断之前先看现在**（2026-12-01）：`intake.alerts.settle`——告警要持续响这么久才诊断（几分钟内自己消失的不花诊断）；诊断之前告警已经消失的事件直接关闭，不诊断、不记经验库、不写报告（`Report.Skipped`）。规则 `job-succeeded-later`（类别 `recovered`，L0）：CronJob 的某次 Job 失败了，但之后同一个 CronJob 又成功过——失败已经过去，告警还响只是因为失败的 Job 对象还留着。

症状的接入用产品自带的映射预设（`intake.alerts.presets`）：`ignore-meta`（Watchdog / InfoInhibitor / severity=none）、`slo-platform`（ErrorBudgetBurn 按标签分成 probe-failure / freshness-burn / latency-burn / availability-burn，SLOMetricAbsent → sli-absent；同一 SLO 的各个窗口是一个事件）、`kube-prometheus`（按对象标签取目标：pod / deployment / job_name …，CronJob 的每次失败合成一个事件）。使用方自己的忽略、改写规则写在前面，先匹配先生效。

---

### 6.6 gitops 修复插件（L1，M5，2026-12-01）

`remedy-fixer-gitops` 落地三个 L1 操作（和 `internal/ai/vocab.go` 的白名单一致）：`set-resources`（`limits.cpu` / `limits.memory` / `requests.cpu` / `requests.memory`）、`set-probe`（liveness / readiness / startup 的 path、port、initialDelaySeconds、periodSeconds、timeoutSeconds、failureThreshold）、`set-replicas`；以及两个**只能作为止血**的操作 `rollback`、`scale-out`（§6.7，AI 把它们写成 fix 会被拒绝）。

**找到写在哪**（仓库布局 = gitops-manifests）：`<app>/app.yaml` 登记应用；namespace `<name>-<env>` → 应用 + 环境（对应多个 → 拒绝）；`services[].workload` → component 和容器。

| component | 写在哪 | 不写在哪 |
|---|---|---|
| kustomize | `overlays/<env>/` 里这个 workload 的补丁文件（没有就建 `patch-<workload>.yaml` 并加进该 overlay 的 `patches:`）；副本数：overlay 已有 `replicas:` 项就改那一项（kustomize 最后应用它，补丁会被覆盖） | base（所有环境共用）；overlay 目录以外的补丁文件（可能被几个环境共用） |
| kustomize + 自定义资源（Argo Rollouts 的 Rollout） | JSON 补丁（按下标 + `op: test` 守住容器名）。策略合并补丁对自定义资源会**整个替换 containers 列表**（实测：镜像丢了） | — |
| Helm | `values-<env>.yaml` 里模板读的那个键（`resources: {{ toYaml .Values.resources }}` → `resources.limits.memory`） | chart 的 `values.yaml` 和模板。模板没把字段放进 values（例：storefront worker 的探针是写死的）→ **拒绝**，改 chart 会影响所有环境 |

**取值范围**（超出一律拒绝，不做"修正"）：CPU 1m…64、内存 4Mi…256Gi 且必须带单位（`128m` 的内存 = 0.128 字节，拒绝）；一次最多涨到当前值的 10 倍；改完后 requests ≤ limits；副本 1…50，被 HPA 管的不改；探针 initialDelay 0…600、period 1…300、timeout 1…60、failureThreshold 1…30，path 只收 URL 安全字符；探针原来不是 httpGet（tcpSocket / exec）时不改 path / port；新建探针必须同时给 path 和 port。目标不明确（多个容器没指定、多个补丁文件、多个同名 workload）→ 拒绝，并说明缺什么。

**怎么改**：和 api-factory 插件、gitops-manifests 的 `scripts/images.py` 同一原则——yaml.v3 只用来定位，修改是行级拼接，没动的行逐字节不变（注释、flow 写法 `{ memory: 64Mi }` 都保留）；改过的行带 `# remedy: <提案 id>`。同一个修法再执行一次 → 「没有要改的」，文件不变。

**效果确认的默认值**：`memory_leak` 的诊断提出 `set-resources` 调大 `limits.memory` 时，提案的 `verify.mitigation` 自动为 `true`（§6.3：调大上限只是止血）；其他类别（如 `resource_limit_misconfiguration`）同样的改动就是真正的修法，不标。（2026-12-01 起 AI 可以把「先调大 limit」写成诊断的 `mitigation`，根因 memory_leak 仍是 L3 只出报告，见 §6.7。）

**按类别的默认确认条件**（2026-12-01）：AI 的诊断没有 `verify`（查询和环境相关，平台不编造）。使用方配置 `verify.defaults` 按类别给模板，写法和规则的 `verify` 相同（`$namespace` / `$name` / `$api` / `$label_<k>` / `$annotation_<k>` 按症状的目标展开，值里有引号、花括号等 → 展开失败），加载时和规则一样检查（必填、expect 写法、变量名、`within` > `hold` + 查询窗口、`source` 存在、类别在词表里）。诊断自己的 `verify`（规则）永远优先；默认值上同样套用 `memory_leak` 的 mitigation 标记。示例见 `deploy/remedy.example.yaml`（`probe_misconfiguration` / `resource_limit_misconfiguration` → 重启次数 == 0，`cpu_saturation` → CFS 限流比例）。

**PR 的范围：只在平台能修、也能确认的地方开 PR**（propose 的 scope 检查，在去重之前）：
- 修复层 L3 / L4，或修法是 issue → 永远不开 PR，只出报告（`propose.issues: true`（默认）时报告里附 issue 草稿的标题；`false` 时连草稿也不附）。issue 插件还没有实现，所以目前没有任何东西会真的开 issue。
- 提案没有确认条件（诊断没有、`verify.defaults` 也没有这个类别，或模板对这个症状展不开）→ 只出报告：「没有确认条件, 合并后无法判断是否修好, 只出报告」。否则合并后 Verifier 报 "no verify spec"，事件永远停在 merged。打开 `verify.fallback`（§6.39，默认关）时，「没有这个类别」的情况改用通用确认（触发告警停了 + workload 健康）；模板展不开的照旧只出报告。
- 两种情况事件都是 `report-only`，提案（会提什么）留在事件上供报告使用。

### 6.7 止血轨道：先止血，后根治（2026-12-01）

部署引起的故障是真实事故里占比最大的一类，而 SRE 的第一反应是**先回滚止血**，再查原因。原来的闭环只有「症状 → 诊断 → 根因修法 → 确认」，止血只是 `verify.mitigation` 的一个结果；`bad_deployment` 是 L3 → 只出报告，AI 也永远提不出「先调大 limit」（memory_leak 是 L3，只能开 issue）。现在每个事件有两条线：

| | 止血（mitigation） | 根因修法（root fix，原来的闭环） |
|---|---|---|
| 目的 | 尽快恢复服务；不需要知道原因 | 消除原因，修在对的层（§3） |
| 修法 | 白名单里的通用操作：`rollback`、`scale-out`、`set-resources`（只能调大 `limits.memory`） | 规则 / AI 的 fix（L1 / L2；L3 / L4 只出报告） |
| 什么时候能提 | 根因在 L1–L4 都可以（L0 外部原因、没有结论时不提）；诊断排除了的不提（`L1-scale-out` → 不加副本） | 照旧 |
| 确认 | 短窗口：默认 `within 2h`、`hold 15m`；最好的结果是 `mitigated`，**永远不 `resolved`** | 照旧 |
| 结束后 | `mitigated` / PR 被拒 → 用同一个诊断继续根因；`not-effective` → 重新诊断（时间对上了不等于是上线引起的） | 照旧 |
| 次数 | 每个事件 1 个；不占根因的 `MaxAttempts` | `MaxAttempts`（默认 2） |
| PR | 一个止血一个 PR（分支 `remedy/mitigation-<op>-<目标>-<hash>`）、去重、拒绝记忆、限流、永不自动合并——和根因 PR 完全相同的规则 | 照旧 |

**契约**（`diagnosis/v1`、`proposal/v1`、`outcome/v1`、`rule/v1` 加可选字段，minor change）：
- `diagnosis.mitigation {fix, verify?, why?, report_only?, reason?}`：和 `fix` 并列；`report_only` 只管止血自己（止血闸门），和诊断的 `report_only`（根因）互不影响。
- `rule.mitigation {fix, verify?, why?}`：和规则的 fix 一样模板展开；verify 自动标 `mitigation: true`；lint：操作必须在止血白名单里、L0 规则不能有止血、verify 和普通 verify 同样检查。
- `proposal.track`（`""` = 根因，`mitigation`）、`proposal.why`；止血提案的 `layer` 是根因的层（改动本身总是 L1 gitops）。
- `outcome.track`、`outcome.op`（`<plugin>/<op>`）。经验库里止血的 outcome 是 `outcomes/<年>/<事件>.mitigation.json`、分支 `remedy/ledger-<事件>.mitigation-<状态>`，标注用 `remedy label set <事件>.mitigation …`。
- `PreviousFix.track`：重新诊断时 AI 能看到试过的止血。

**谁提止血**：
- **规则**：`rules/deploy-regression-rollback.yaml`——症状（latency / availability burn）开始前 30 分钟以内目标的镜像换过（`$label_remedy_change_*`），诊断时告警还在响 → 原因 `bad_deployment`（L3，issue 草稿），止血 = 回滚。案例：命中 2 个，不命中 4 个（太久以前、只是重启、已经恢复、上线在症状之后）。优先级 15：高于 `load-beyond-default`（刚上线就出问题先回滚），低于 `hotspot-row-lock`（等锁的证据更具体）。
- **AI**：结论里可以另给 `"mitigation": {"plugin":"gitops","op":…,"fields":…}`（提示词在词表之后说明，bundle 评测的提示词前半部分不变）。平台检查：白名单（`ai.ValidateMitigation`，`scale-out` 的 `by` 1..10、`set-resources` 只收 `limits.memory`）；**回滚必须有平台自己的事实**：`recent_change` 说目标镜像在症状前 0–30 分钟换过，否则丢弃；回滚的版本（from / to / 容器）一律取自上下文，模型写的版本直接丢掉。然后过止血闸门（§5：按操作算准确率，样本不足 → 只出报告，报告里写出会提的止血）。

**最近变更上下文**（`internal/context/recentchange`，配置 `recent_change: {source, lookback: 2h}`）：按症状开始时刻做两条只读即时查询——
- `min by (container, image) (kube_pod_container_info{…} * on(namespace, pod) group_left() kube_pod_start_time{…})`：现在跑着的镜像和最早一个 pod 的启动时间；
- `count by (container, image) (max_over_time(kube_pod_container_info{…}[2h]))`：窗口里出现过的镜像。

pod 选择 `<name>-<hash>-<hash>`（Deployment / Argo Rollouts）或 `<name>-<序号>`（StatefulSet），`api` 不会选到 `api-worker`。最新的镜像在窗口内启动、窗口里恰好还有一个别的镜像 → 镜像变更（from → to，时刻 = 第一个新 pod 启动）；镜像没变但 pod 新启动 → `restart`（配置 / 环境变量变更，回滚不了镜像，规则不命中）；窗口里有多个旧镜像 → 取最后一个持续健康的版本（2026-12-02，§6.8；都不健康才「不明确，不回滚」）。结果写进目标标签（`remedy_change`、`remedy_change_lead_seconds`、`remedy_change_tag_from/to` …）给规则用，文字写进 `remedy.recent_change` 给 AI（文档 `recent_change`）。没用 `kube_deployment_metadata_generation`：扩缩容也会让 generation 变，分不出上线。

**仓库事实要有因果性**（2026-12-07，v5 错误分析）：`remedy_change_gitops` 原来是「窗口内有改了渲染的提交 + 有一次 pod 重启」就为 1，上一题留下的提交、live 编辑引起的滚动都被当成来源，覆盖了对的 `out_of_band`。现在：① 上线由 target 的 ReplicaSet 定位（`kube_replicaset_created` × `kube_replicaset_owner`，一个 pod 模板一个 ReplicaSet；扩缩容、pod 重启不产生），要求提交之后的**第一个** ReplicaSet 在 `recent_change.sync_window`（默认 5m）内出现，并且之后没有别的 ReplicaSet（模板没被别人再改过）；查不到 ReplicaSet 序列时退回 pod 启动时间，窗口相同；② 提交改了哪些字段（`remedy_repo_commit_paths`，只有名字）写进给模型的文字并交给 `decide`：只有改动落在结论的 where 的修法面内才由平台定 `gitops_change`（数据库内部、下游、未声明对象的故障不可能由 workload 的提交引起）；③ 目标 workload 的漂移（线上与仓库不一致）优先于仓库提交；④ pod 的镜像不是它 ReplicaSet 模板里的（`remedy_k8s_pod_mutated`）= 原地改过，不当 gitops 上线；⑤ 漂移检查看不到的故障（凭据、网络对象、下游、env 值、卷、参数、污点）模型的 `out_of_band` 保留并标「未验证」；⑥ 结论存 `origin_model` 和 `origin_source`（model / category / repo / drift / facts）。

**部分回滚**（2026-12-10，实验，`propose.partial_revert`，默认关）：整个提交回滚会把提交里与故障无关的改动（人们常把多个改动放进一个提交）一起撤掉。先问确定性办法：平台已知提交改了哪些字段和结论的修法面（`decide.FixSurface`）。开关打开时，提案器把修法面（字段名，`remedy_fix_surface`，不进提案 id）交给 gitops 插件，插件把提交按块（hunk）反向拆开，只撤销「单独撤销时对渲染出的 workload 的影响全在修法面内」的块，其余原样保留；PR 说明列出撤销了哪些字段、保留了哪些字段及原因（只有字段名，不含值）。只在能可靠分开时才做，每一步用渲染核对：提交只修改文件（无新增 / 删除 / 重命名 / 模式 / 二进制）、不改 workload 引用的 ConfigMap、每个块单独撤销时影响只在修法面内或只在面外（混在一起 = 分不开）、全部选中的块撤销后 workload 与「提交之前」只差面外的那些字段且别的对象不变、在工作副本上渲染结果一致。任何一条不满足 → 退回整个提交回滚（原来的保守行为），PR 说明写明原因。提交只改了面内字段时，结果与整个回滚逐字节相同。执行后的症状校验与自动撤回（动作策略第 2 条）不变。

**部分回滚的保护**（2026-12-10，离线模拟后补上）：修法面来自诊断。诊断把大类指错时，「修法面内」恰好是提交里错误的那一半——只撤它会撤掉无关改动、把真正的故障留下，而插件自己的核对、平台下发前的闸门都看不出来（离线模拟：诊断指错的 34 次里 25 次如此，整个回滚 0 次；第二轮的撤销会去撤平台自己的撤销，也补救不了）。所以只有「不可能引起故障」的改动才保留，拿不准一律整个回滚：
1. 要保留的每个字段都不在任何大类的修法面里（`decide.FaultRelated` 为假：部署自身的元数据、发布策略、`minReadySeconds` 等）→ 可以部分回滚；
2. 要保留的字段只要有一个在任何大类的修法面里（资源、探针、环境变量、卷、调度、镜像、端口、Pod 模板元数据、整个容器……，以 `fixSurface` 表为准，不另立清单）→ 整个回滚，PR 说明写明「这些字段可能引起故障，诊断大类不对时只撤面内会留下故障」；
3. 判断不了 → 整个回滚并写明原因：workload 引用的 ConfigMap 也改了（即使 workload 字段全在面内，也说明，不再静默）、要保留的改动会改到 Pod 规格而该字段不在任何修法面里（例如 `terminationGracePeriodSeconds`、`lifecycle`）、字段列表被截断、文件新增 / 删除 / 重命名、一块里混着面内外、块应用不上或渲染失败、结果不是预期。
每次部分回滚的请求都由插件写一行日志（做了什么或为什么退回整个回滚；只有原因键和字段路径，没有值），插件客户端在成功调用后把插件的 stderr 行转进平台日志（每次最多 20 行、每行最多 512 字符）。效果：模拟里的最坏结果 27 → 0，仍保留的只剩元数据注解、发布策略、`minReadySeconds` 这类夹带（动物园真实实验的注解夹带仍走部分回滚）；夹带是资源、探针、环境变量等真实配置时，结果与整个回滚相同。**局限**：只在 kustomize 形状的仓库、一种工作负载（带旁挂容器的 Deployment）上验证过，Helm 仓库没试；「不在任何修法面里」依赖 `fixSurface` 表本身完整：Pod 规格之外、表里也没有、却能引起故障的 workload 字段（例如 `paused`、`progressDeadlineSeconds`）会被当作无关而保留，要靠以后把它们补进表里；同一字段被多次提交修改时插件只撤最新改变渲染的提交，这是原有限制，保护不改变它。

**回滚怎么落地**（gitops 插件 `rollback`）：
- kustomize：这个环境 overlay 的 `images:` 里、名字等于容器镜像（去掉 tag）的那一项的 `newTag`；overlay 没有这一项（版本写在 base，所有环境共用）或用 `digest` → 拒绝。
- Helm：模板 `image:` 行读的 `…tag` 键，写在 `values-<env>.yaml`；env 文件没设置这个键（用 chart 默认值）→ 拒绝；多容器 → 拒绝。
- **上一个版本**：工作副本里这个文件的 git 历史（`git log` + `git show`，只读），当前值之前最近的一个不同的值；平台的上线记录（`from` / `to`）用来核对：`from` 必须是文件里现在的值（否则可能已经有人改过 → 拒绝），历史里的上一个版本必须等于 `to`（对不上 → 拒绝，交给人）。没有历史（GitHub 的浅克隆）→ 用平台记录的 `to`，PR 说明写明出处；两样都没有 → 拒绝。PR 说明写「从哪个版本回到哪个版本、那个版本是哪次提交之前用的、为什么回滚（上线后 N 秒开始）」。
- 插件拒绝（判断不了上一个版本等）→ 这个事件不再提止血，直接走根因；forge / 插件故障 → 下一轮重试。

**加副本**（`scale-out`）：现在的副本数（overlay 的 `replicas:` 项 → 补丁 → base；Helm 的 values 键）+ `by`（1..10），上限 50，被 HPA 管的拒绝。**调大内存上限**：止血时（插件收到 `remedy_track: mitigation`）只能调大，调小拒绝。

**重启为什么不在里面**：重启不是 gitops 改动（只会改一个 annotation 让 Deployment 滚动，改动本身不表达任何状态），平台对被观察的系统只读、只开 PR（§0.4）；而且重启后症状消失的确认会把真正的原因（泄漏、坏数据）藏起来。需要重启时由人做。

**止血的确认**：规则自己的 verify；AI 的止血用配置 `verify.mitigation`（按操作名，`"*"` = 任何操作，加载时和规则的 verify 一样 lint，within / hold 不写时是 2h / 15m）。没有确认条件 → 不开止血 PR（和根因一样：合并后无法判断有没有用）。

**已知的取舍**：
- 止血之后根因修法的确认会受止血影响（症状已经被压住，根因修法的确认很容易「通过」）。根因修法要真正证明有效需要 `verify.cause`；没有 cause 的根因 `resolved` 只说明「止血 + 根因修法之后症状没有回来」。
- 止血和根因按顺序走，不并行：同时开两个 PR 会互相影响确认，而且两个 PR 可能改同一个文件。
- 回滚只覆盖镜像。配置 / 资源的变更（`restart`）回滚需要 gitops 仓库里那次提交的 revert，还没做。

### 6.8 修法模板、只读的 workload 规格、修法和症状的一致性（2026-12-02）

故障动物园（§11）5 次运行里，检测 10/10，但 AI 常常**诊断对了却给不出修法**（探针、内存上限：L1 结论停在 no-fix），或者给出和症状对不上的修法（CPU / 延迟的症状被提「调大内存」）。原因是模型看不到它要改的东西，也不该自己写改动。

**只读的 workload 规格**（`workload_spec: true`，`internal/context/workloadspec`）：目标 workload 在 gitops 仓库默认分支里**渲染后**的样子（`kustomize build` / `kubectl kustomize` / `helm template`，用 gitops 插件同一套「写在哪」的解析）——镜像、命令、env、端口、三种探针、resources、副本数——作为文档 `workload_spec` 给 AI。Secret 只写引用名，名字像密码 / token 的字面值和 URL 里的密码不显示。这是**期望状态**：集群外的手工改动（`kubectl set image`）只在 Prometheus 里看得到，文本里说明了这一点。需要 `workload_repos`（目标 → 仓库）。

**修法模板**（`internal/ai/template.go`）：有模板的类别，模型不写 FixSpec，只**选模板、填参数**；平台检查每个参数（数量的写法、整数范围、路径字符、端口名），再自己拼出 FixSpec：

| 类别 | 模板 | 参数 |
|---|---|---|
| `probe_misconfiguration` | `set-probe` | probe*（liveness / readiness / startup）、container、path、port、initial_delay / period / timeout / failure_threshold |
| `resource_limit_misconfiguration` | `set-resources` | container、limits / requests 的 memory / cpu |
| `cpu_saturation` | `set-cpu` | container、limits.cpu、requests.cpu |
| `traffic_spike` | `set-replicas` | replicas* |
| `bad_deployment` / `image_config_error` | 止血 `rollback`（平台按类别自己补，无参数） | 版本取自最近变更的记录（§6.7） |

gitops 的这几个操作不再作为「原始操作」出现在提示词里。结论被接受、类别有模板、却没给能用的修法 → **多一轮**只问模板参数（不占 `max_turns`；模型可以回答 null + 理由）。插件写完之后做**渲染检查**（dry-run 的等价物）：这个环境还能 `kustomize build` / `helm template`，目标 workload 还在、requests ≤ limits；渲染失败 → 插件拒绝。没有渲染工具时跳过检查并在 PR 摘要里写明。

**恢复探针**（模板 `restore-probe` / gitops `restore-probe`，2026-12-03，外部基准 ITBench 的反馈）：`set-probe` 只能改模型说出的路径、端口、时间参数；一次上线把探针整个改坏时，更可靠的修法是**恢复到这个环境上一次不同的样子**。插件在检出的仓库历史里逐个渲染应用目录较早的提交（最多 30 个，和渲染检查同一套 kustomize / helm），找到容器的这个探针和现在不同的最近一个版本，再按 set-probe 写进**这个环境**（路径、端口、时间参数；现在有、以前没有的时间参数写 Kubernetes 默认值，overlay 补丁删不掉 base 的字段），范围检查照旧。以前没有这个探针（是那次改动加的）、以前不是 httpGet、浅克隆 → 拒绝（删除 / 改形状是人的改动）。`probe_misconfiguration` 的模板现在有两个：`set-probe`（优先）和 `restore-probe`；没有在动物园 / 回放里评测过。

**修法和症状的一致性**（`consistency: {source}`，`propose.Consistency`，开 PR 前）：平台用自己的只读查询确认目标**有这个修法作用的信号**——调大内存要有 OOMKilled 或内存接近上限（> 85%），调大 CPU / 加副本要有 CPU 限流（> 10%）或用量接近上限（> 80%），改探针要有重启或没就绪的 pod；任何一个备选成立即可（kube-state-metrics + cAdvisor 的内置查询，可按信号替换）。不成立 → 只出报告，写明看到的数值。回滚不在这里查（它要求最近变更的记录）。

**回滚恢复整个镜像引用**（2026-12-03，外部基准 ITBench 发现）：一次坏的上线同时换了镜像的仓库和 tag 时，只把 tag 改回去会留着错的仓库，回滚没用。kustomize 的 `images:` 项现在按整个引用（`newName` + `newTag` + `digest`）比较历史、整体恢复；坏版本新加的 `newName` 恢复成 base 的仓库；之前没有 digest 而现在用 digest 固定的 → 拒绝（需要人改）。平台的上线记录只知道 tag：只按 tag 核对，仓库照历史。Helm 的 values 仍只恢复 tag 键（repository 键没做）。

**按 digest 固定的镜像也能回滚**（2026-12-05）：版本 = digest（有 digest 时）否则 tag。只有 `digest`、没有 `newTag` 的 `images:` 项把 digest 恢复成上一个已知正常的值（历史 + 平台记录核对；平台记录里的版本这时是 `@` 后面的 digest，计划阶段接受 tag 或 digest）；workload 自己的 `image:` 写成 `repo@sha256:…` 不影响。Helm：环境的 values 设了 digest 键（`…digest`）就回滚 digest 键，否则 tag 键，否则模板只读一个存整个引用的键（`image: {{ .Values.image }}`）时整体恢复。拒绝：用 digest 固定、平台记录却是 tag（改 tag 不换镜像）；Helm 的键和记录的种类不同（tag / digest）。

**回滚的目标版本**（§6.7 的补充）：窗口里有多个旧镜像时，不再「判断不了」，而是取**最后一个持续健康的版本**：每个镜像在窗口里「至少一个容器就绪」的分钟数（kube-state-metrics 的就绪 × 容器镜像，1 分钟子查询）≥ `recent_change.min_healthy`（默认 10m）的里面，最后一次就绪最晚的那个。镜像名按 Docker Hub 的写法归一（`docker.io/x:1` = `x:1`；动物园里同一个镜像两种写法曾被当成「从 8605363 换到 8605363」）。插件那边：平台选的版本比仓库历史里紧挨着的上一个更早时，只要这个环境的历史里用过它就接受（`HistoryHas`），PR 说明写明「紧挨着的上一个版本不健康」；历史里没有的版本照旧拒绝。

### 6.9 横向扫描：一个修法确认修好之后，同一范围里有没有同样的缺陷（2026-12-02）

同一个错误常常不只在一个地方：一次「统一收紧资源」的提交会把几个服务的内存上限都压低，一份复制粘贴的探针配置会在几个 workload 里一起错。修好一个之后，平台用**确定性的检查**（不问模型）看同一范围里的其他 workload（`internal/scan`）。

- **触发**：根因的修法（不是止血）上线后**确认修好**（verify → `resolved`），修法是 gitops 插件的操作。横向扫描开出来的事件修好之后不再触发（不连锁）。只出报告的实例没有确认，永远不触发；`remedy scan` 可以手动、只读地跑。
- **范围**（`horizontal_scan.scope`）：`repo`（默认：目标 gitops 仓库里每个应用的每个环境，用修复插件同一套渲染：`kustomize build` / `helm template`）或 `namespace`（只看同一个环境；动物园用它，两个 lane 共用一个仓库）。
- **缺陷类别 = 修法作用的东西**（不是诊断类别的名字）：

| 修法 | 类别 | 检查（任一成立） | 机械修法（经修法模板 `ai.BuildFix` 拼出，范围检查照旧） |
|---|---|---|---|
| `set-probe` | 探针 | 存活探针 httpGet 路径 ≠ 同端口就绪探针的路径；存活探针 `period × failureThreshold < 15s` | 存活探针路径 = 它自己的就绪探针路径，时间参数沿用已确认修好的那个修法（没有则 10s × 3） |
| `set-resources`（memory） | 内存上限 | `limits.memory` < 下限（默认 32Mi）；1h 峰值 ≥ 上限的 85%；1h 内 OOMKilled。没有 `limits.memory` 也报告，但不给修法 | 上限 = max(2×现值, 2×峰值, 2×下限, 已确认修好的值)，不超过现值的 10 倍，16Mi 取整；requests 大于新上限时一起调 |
| `set-resources`（cpu） | CPU | 1h 内被节流的 CFS 周期 ≥ 25%（只看指标：没负载时 CPU 上限低不算缺陷） | `limits.cpu` = max(2×现值, 已确认修好的值)，≤ 10 倍 |
| `set-replicas` / `scale-out` | 副本 | Deployment / Rollout 有 Service 选中（对外服务）、只有 1 个副本、没有 HPA；StatefulSet、Recreate、挂 PVC 的（数据库）不查 | 副本 = 2 |

  指标都是只读查询（`horizontal_scan.source`），只用来定「正在发生 / 潜在」和数值；没有指标来源时只做清单检查（CPU 不查，报告写明）。阈值可配（`memory_floor` / `near_limit` / `throttled` / `window`）。
- **输出**：一节「横向扫描」报告（`<reports>/scan-<事件>.md` + `.json`，`remedy once` 的 `Scans`）：每个发现的 workload / 容器、正在发生还是潜在、哪条检查、证据（清单里的值 + 查询和结果）、机械修法；没问题的 workload 也列出来（对照）。已经有进行中事件的 workload 标「已有事件在处理」，不另开。
- **开 PR 只在实验环境**（`horizontal_scan.open_prs: true`，要求 `lab: true` 且 `mode: pr`，否则配置加载失败）：有机械修法的发现开成一个事件（`source: horizontal-scan`，诊断者 = 规则 `horizontal-scan/<类别>`，证据作为已复核的声明，状态 diagnosed），下一轮走**正常的提案路径**：L 层范围（L3/L4 只出报告）、默认确认条件、修法 / 症状一致性（潜在的缺陷没有信号 → 只出报告，这是预期）、按操作的精度、每仓库 PR 上限、拒绝记忆、插件的渲染检查。默认（真实系统）只出报告；report-only 实例什么都不开。

### 6.10 事件 → 回归 fixture（2026-12-02）

每一个结束的事件都是一道潜在的回归题：回放（§11.1）能在几分钟里重跑告警之后的部分。要把它变成题，难的是**标准答案**——不能用模型自己的诊断（错的诊断会被固化成「正确答案」）。

- **格式**：回放的 `zoo-replay/v1` fixture（`internal/regress`），加上 `id`、`expect`（类别 / 也算对的类别 / 目标 workload / 修法 / 终态；修法、终态为空 = 只知道类别，只比类别）、`label`（状态 + 来源）、`origin`、`data_class`。
- **标准答案只来自三处**：
  - `zoo-scenario`：动物园场景声明的期望（注入的故障已知）。回放时以场景目录里**当前**的期望为准（场景的期望改了，fixture 跟着变）；
  - `human`：人在经验库里的标注（`remedy label set` 的 correct → 那次的类别（和确认修好的修法）；incorrect + actual → actual 类别，修法未知），用 `remedy regress sync` 同步；或者直接 `remedy regress label`；
  - `verified-resolved`：平台的根因修法合并、确认修好（`resolved` + 合并的 PR），之前没有止血（止血之后的「修好」说明不了根因），**而且确认超出了症状本身**（`outcome.verified` 含 `cause` 或 `workload_health`，§6.3；2026-12-03 起）——类别和那个起作用的操作。这之前写的 verified-resolved 标注没有记下确认看了什么：`remedy regress list` 显示 `needs-recheck`，不计分，等人用 `remedy regress label` 确认。
  其余（只出报告、L0 自己好了、被拒绝……）收集为 **`pending-label`**：不回放、不计分，回放摘要里列出来等人标注。
- **平台侧收集**（任何实例，`regression: {dir, data_class, instance}`，默认关）：诊断时快照（上下文之后的症状、诊断时刻、目标应用在 gitops 默认分支上的目录——修法合并之前的样子）写到 `<dir>/.open/`，事件结束（resolved / report-only / no-fix / rejected 的根因结果）时补上诊断复核过的查询结果、当时的结论（只作对照）和标注，写 `<dir>/<事件>.json`。没有 TSDB：回放只能答记录下来的查询（「部分」）。
- **动物园侧**（`e2e/zoo/runner/regression.go`）：每次 live 运行（主集合）结束，**没有完全对的场景**从这次的 fixture 生成回归 fixture（场景标注），每个场景最多 2 个；TSDB 从这次的拷贝里**切出覆盖事件前 3h 到后 30m 的 2h 块**（原样拷贝块，过了最后一个块再带上 head；一个 fixture 约 50–100MB；先试过 `promtool dump-openmetrics → create-blocks`，会丢掉 staleness 标记，刚结束的告警在 ALERTS 里还算着，被对照查询发现，弃用），放在 `<work>/replay/tsdb/regress/<id>`，不参与 7 份的轮换），切完用 4 条对照查询在每个事件的诊断时刻比对完整副本和切片，不一致就不写。手动：`zoo.sh regress <fixture 目录> [-origin …] [场景…]`。回归集合在数据仓库 `zoo/replay/regression/`，定期评测的 run-1 之后回放一遍（n=1）。
- **数据**：写之前脱敏（Secret 的 data / stringData、名字像密码 / token 的 env 字面值和键值、URL 里的密码、PEM 私钥、常见 token 格式），写之后再查一遍，还有像密钥的内容 → 不写（`remedy regress check` 同样的检查，只报位置不报内容）。`data_class` 只能是 `synthetic`（动物园 / 测试环境）或 `personal`（自己的集群）：看业务系统（业务 / 客户数据）的实例不能打开这个功能，这类数据永远不进 fixture。

### 6.11 SLI 缺失：是告警定义的问题还是应用的问题（2026-12-02）

slo-platform 的 `SLOMetricAbsent`（Pyrra 的 `absent(<SLI 选择器>)`）只说「SLI 没有数据」。一个 report-only 实例 11-25 的 6 个（storefront api，3 个环境 × 可用性 / 延迟）在 12-01 的升级测试里**全部**被诊断成 `observability_gap`，但理由大多是错的：qwen 说「app 标签从 api 变成了 web」「路由改成了 `GET /{$}`」——那是去掉 `app` 之后查到的**调用方 web 自己的**序列；sonnet 说「web 还在发上游请求、api 导出 0 个样本」——web 的上游请求是发给 catalog 的。真因：11-23 storefront v2 S1 之后 web 不再调用 api（`upstream_requests_total{upstream="api"}` 从那天起为 0），11-25 api 重启，按请求计数的序列不再出现（storefront 的导出器在第一次请求前什么也不导出，`scrape_samples_scraped` = 0）。告警没错，**SLO 定义过时了**：12-01 由人退役了这两个 SLO（gitops-manifests #194）。

所以对 SLI 缺失，平台在诊断旁边跑一组**确定性检查**（`internal/obsgap`，不问模型，不看诊断的类别），按告警开始的时刻执行：

| 顺序 | 检查 | 结论 | 哪一边 |
|---|---|---|---|
| 1 | SLI 选择器现在有序列 | `present` | 没有缺口 |
| 2 | 目标（选择器里的 `app`）没有 `up` 序列或全是 0 | `not_scraped` | 应用 / 部署（ServiceMonitor、端口） |
| 3 | 目标导出这个指标，选择器里某个标签在回看窗口（24h）前有这个值、现在没有，且**正好一个**新值 | `label_drift` | 定义：改 matchers |
| 4 | 目标没有这个指标；调用方的出站计数器（`callers`，例 `upstream_requests_total{upstream=<目标>}`）存在、窗口内调用目标 0 次 | `idle_target` | 定义：退役 SLO，或只留在有流量的环境 |
| 5 | 同上但调用次数 > 0 | `export_broken` | 应用（埋点 / registry），只出报告 + 建议 |
| — | 其余（新值多个、看不到调用方指标、选择器里没有目标标签） | `undetermined` | 只出报告 |
| — | 告警的 SLO 已经不在定义里 | `slo_gone` | 已经改过，不提 |

- **选择器**取自定义（slo-platform 实例的 `<app>/app.yaml`，`slo` 标签 = `<app>-<名字>`，可用性 → 总数计数器，延迟 → `<metric>_count`），没有时取告警规则的 `absent()` 表达式。
- **定义一侧的修改**（`remedy-fixer-slo-platform`，行级修改、没动的行逐字节不变）：`retire-slo`（连同 `capacity.slos` 里的引用；全部退役 / 容量测试只剩被退役的 → 拒绝）、`set-slo-environments`（各环境逐个查调用量：有的忙有的闲 → 只留忙的；有环境看不到调用方 → 只出报告）、`set-slo-matcher`（一个标签值，正好出现一次才改）。确认条件：这些 SLO 的 `SLOMetricAbsent` 不再响（3d 内持续 1h）。
- **一个缺口一个修改**：缺口的键是「结论 / 应用 / 目标」（label_drift 是「SLO / 标签 / 旧值」），不含环境和事件。6 个事件 → 1 个缺口 `idle_target/storefront/api` → 1 个修改（退役两个 SLO）。
- **闸门照旧**：`observability_gap.open_prs`（只在 mode pr、definitions.repo）时，定义一侧且有修改的缺口开成一个事件（来源 `obsgap`，规则 `obsgap/<结论>`，类别 `observability_gap` L2，同一个缺口的事件还开着就不再开），走正常的提案路径：L 层范围、确认条件、按操作的精度、每仓库 PR 上限、拒绝记忆、插件自己的拒绝。默认只出报告（`<日期>/<事件>.obsgap.md / .json`，和事件报告放在一起）。report-only 实例不改定义。
- **验证**（12-02，只读，经 GET-only 的 kubectl proxy 查该实例的 Prometheus）：`remedy obsgap` 对 6 个事件、用 #194 之前的定义 → 6 个都是 `idle_target`、各环境都 idle、1 个缺口、修改 = 退役 api-availability / api-latency；插件对 #194 之前的 `storefront/app.yaml` 的结果和人手改的 #194 在结构上**完全一致**（只差 #194 顺手改的两行注释 / 说明）。用现在的定义 → 6 个都是 `slo_gone`（已经改过，不提）。没有应用一侧的缺口。
- **没有自动化的**：slo-platform 产品本身的 runbook 的 SLOMetricAbsent 一节只写了「没人导出 / 抓不到 / 改名」，没有「没有流量」——AI 和人都会先往「改名」想。这是一次性的文档修改（slo-platform PR #42），不是平台生成的。

### 6.12 同类事件 ≥ 2 → runbook 草稿（2026-12-02）

同一种问题第二次出现时，第一次的调查应该已经变成步骤。`internal/runbook` + `remedy runbook`：

- **同类** = 类别（人的标注 `actual` 优先，其次诊断的类别；`unknown` 和没有结论的不算）+ workload 签名（namespace 去掉环境后缀 `-dev/-staging/-prod/…` + workload 名）。≥ `--min`（默认 2）个事件 → 一份草稿。平台自己开的事件（横向扫描、SLI 缺口）不算。
- **来源**：报告目录（report-only 的 `<日期>/<事件>.md`；12-02 起旁边多一个 `<事件>.incident.json`（完整事件），旧报告从 Markdown 头解析症状、从 `.ai.json` 取诊断；同一事件在多个目录里取诊断时刻最新的）和 / 或状态库（`--store`）。旁边有 `.obsgap.json` 的带上 §6.11 的检查结果。
- **内容全部确定性生成**（同样的事件 → 同样的文字）：症状（告警、类型、namespace、共同 / 各次不同的标签）、证据查询（SLI 缺失时是 §6.11 的检查顺序；另列诊断里复核成立的查询，namespace 换成 `<namespace>`）、诊断步骤（SLI 缺失用固定的判断顺序；AI 的假设和排除只作对照，和确定性检查不一致时以检查为准）、修法、确认条件、事件表。**模型只写「概要」里的一段**（`--model-cmd`，便宜的本地模型，标明是模型写的，事实以各节为准）；不开也完整。
- **去重**：一个 runbook = 一个文件（`<dir>/<类别>--<应用>-<workload>.md`）= 一个 PR（分支 `remedy/runbook-<slug>`）。生成的内容在 `<!-- remedy:begin … -->` / `<!-- remedy:end -->` 之间；标记之外是人的，更新时保留（PR 分支上的人工修改也保留）。PR 还开着 → 更新它的分支并评论，不开第二个；内容没变 → 什么也不做；文件已在默认分支 → 新 PR 更新它。
- **放在哪**（2026-12-03 改）：runbook 描述的是使用方的系统，所以默认放在**被描述的 workload 自己的仓库**的 `docs/runbooks/`，不放进平台或其他产品的仓库（产品仓库不含使用方的环境）。`remedy.yaml` 的 `runbook:` 一节按应用（namespace 去掉环境后缀）指定仓库：`runbook: {dir: docs/runbooks, repos: [{app: storefront, repo: owner/storefront}]}`（第一个匹配的生效，`dir` 可按条覆盖）；`remedy runbook --config remedy.yaml` 读它，`--repo` / `--dir` 对所有 runbook 强制覆盖。找不到仓库的 runbook 只写 `--out`，不开 PR；不加 `--open` 时只打印每个 runbook 会去的仓库 / 路径。被描述系统的仓库接上 docs-platform 的一致性检查后，过时的指标名、路径会被标出来。第一份真实草稿（6 个 SLOMetricAbsent，`observability-gap--storefront-api`）最初开在 docs-platform 仓库（PR #17），按这条规则移到 storefront 仓库的 `docs/runbooks/`。

### 6.13 信号上下文：请求量相对平时、kubelet 的探针结果（2026-12-02）

动物园里 traffic-spike 一次也没得分（回放 0/3、回归 0/3）：模型看到 CPU 被限流就选 cpu_saturation / resource_limit + `set-resources`，因为证据里没有「请求量比平时高多少」。probe-wrong-path 不稳定：模型不去比较 workload_spec 里存活探针 `/health` 和就绪探针 `/healthz`。两个都是**平台能确定地算出来的事实**，不该指望模型自己想到去查。

**上下文插件 `signals`**（`internal/context/signals`，配置 `signals: {source, requests?, window?, baseline?, gap?, probe_window?}`）：所有查询都是只读的即时查询，**时刻由症状开始时刻决定**（不用「现在」），所以回放（TSDB 拷贝）和 live 得到同一个答案：

| 事实 | 查询（默认） | 时刻 | 标签（规则用 `$label_…`） |
|---|---|---|---|
| 现在的请求量 | `sum(rate(http_requests_total{<目标的 pod>}[5m]))`（`requests` 可换，`$selector` / `$window`） | 症状开始 | `remedy_load_rate` |
| 平时 | 上面的查询在 `[1h:1m]` 里的**中位数** | 症状开始 − 15m | `remedy_load_baseline` |
| 比值 | 现在 / 平时（平时 < 0.05 req/s → 空：新服务、几乎没流量时比值没有意义） | | `remedy_load_ratio` |
| 诊断时的请求量 / 比值 | 1 分钟速率在最近 3 分钟里的**最大值**（`max_over_time((…[1m])[3m:30s])`），**不带时间**（live = 诊断时刻；回放的代理把它钉在 live 的诊断时刻） | 诊断时 | `remedy_load_rate_now` / `remedy_load_ratio_now` |
| 副本 | `kube_deployment_spec_replicas` / `kube_statefulset_replicas` | 症状开始 | `remedy_load_replicas` |
| 建议副本 | 现在 × ceil(两个比值里小的那个)，至少 2 倍、一次最多 4 倍、≤ 50；比值 < 1.5 不建议 | | `remedy_load_replicas_suggested` |
| 探针结果 | `sum by (container, probe_type, result) (increase(prober_probe_total{…}[10m]))`（kubelet `/metrics/probes`） | 症状开始 | `remedy_probe_{liveness,readiness}_{failed,ok}` |

平时用**中位数**：基线那一小时里的低谷（别的故障、重启）和更早的一次高峰（短于半小时）都不影响它。两种动物园里都碰到了：cpu-stress 回归 fixture 的基线小时里 api 有 20 分钟几乎没流量（用平均 ≈ 2 → 比值 2，正常流量像高峰）；第一版用最大值，，第二次 live 的 traffic-spike 在第一次之后 1 小时内跑，基线被上一次的高峰抬到 2980 req/s（平常 4.5）→ 比值 0.13，没命中。诊断时用「最近 3 分钟里最忙的 1 分钟速率」而不是瞬时值：过载的服务是一阵一阵地回应的（pod 重启、抓取缺口），1 分钟速率在 ≈0 和满载之间跳（回归 fixture 里 0.3 ↔ 1400）。同样的内容以文本给 AI（文档 `load`、`probes`；**只在和这个症状有关时给**：`load` = 症状是 cpu-throttling，或比值 ≥ 1.5；`probes` = 有探针失败。标签总是写。回放里两个文档总是给时 db-down（可用性消耗、流量平稳、探针正常）从 3/3 掉到 1/3 + 1/3，main 同一个 fixture 3/3：模型被引去查重启和资源上限），文本里写明比值 ≥ 3 是什么、0.5–1.5 是什么（「流量没变：CPU 饱和来自 pod 内部，不是 traffic_spike」）、< 0.5 是什么（请求少了：上游 / 客户端，或这个 workload 答不了）；探针文本只在规则同样的门槛成立时才说「存活探针本身错了」。没有指标 → 标签为空、文本写「没有数据（不是没有流量的证据）」。

workload_spec 插件另外给探针的事实标签（`remedy_probe_container`、`…_liveness_path`、`…_readiness_path`、`…_path_differs`、修法用的时间参数 `…_fix_period` / `…_fix_failure_threshold`：现值，存活探针 15 秒内就杀时为 10s × 3——和横向扫描 §6.9 的探针检查同一个判断）。

**两条规则**（规则先于 AI，§4）：

- `traffic-spike-scale-out`（cpu-throttling / latency-burn / availability-burn）：开始时和诊断时的比值都 ≥ 3、建议副本 > 现在、CPU 饱和（诊断时刻：限流 > 10% 或用量 / 上限 > 80%，和修法 / 症状一致性 §6.8 同一组信号）→ `traffic_spike` L1，`set-replicas` = 建议副本；确认 = 限流 < 25%。优先级 12（低于上线回归的回滚 15）。**反例**：CPU 被 pod 里自己的东西吃满、流量没变（比值 ≈ 1）→ 不命中，照旧交给 AI（cpu_saturation）；流量涨了但 CPU 没饱和 → 不命中；平时没流量 → 比值为空 → 不命中；高峰已经过去（开始时 ≥ 3、诊断时回到平时）→ 不命中。
  **为什么要两个时刻**：第一版只看症状开始时刻，live 验证里 cpu-stress 紧接着 traffic-spike 跑，api 的 CPUThrottlingHigh 开始时（上一个场景的 spike 删掉后 2 分钟）5 分钟速率里还有高峰的尾巴（1940 req/s，平时 ≈ 4）→ 被判成流量高峰、api 加到 8 个副本（压力进程在每个 pod 里，加副本没用）。诊断时（3 分钟后）api 已回到 ≈ 4 req/s（×1）。只用「开始前几分钟的最小值」不行：回归 fixture 里高峰开始 1–2 分钟就出告警，而且过载时计数器一阵一阵的。**仍然会误判的**：高峰结束后 3 分钟以内就诊断（live 里 12:22 时最近 3 分钟最忙的 1 分钟还是 2743 req/s）。
- `probe-liveness-wrong-path`（crash-loop / pod-not-ready）：存活路径 ≠ 同端口的就绪路径、存活探针失败占它运行次数的 ≥ 15%（过载时偶尔超时的几次不算：动物园 traffic-spike 的 web 是 5–8%，probe-wrong-path 的 api 是 22–44%）、就绪成功 > 0 且就绪失败 ≤ 20% → `probe_misconfiguration` L1，`set-probe`：存活路径 = 就绪路径，时间参数见上。存活和就绪都在失败（进程本身不回应）、或路径相同 → 不命中。

**类别和信号的一致性**（`propose.Consistency.CheckCategory`，开 PR 前，和 §6.8 的修法 / 症状一致性一起）：结论是 `traffic_spike`（不管是规则还是 AI），而平台的 `remedy_load_ratio_now` < 1.5 → 只出报告，写明比值。回放里 AI 读到「开始时 ×485、诊断时 ×1」仍然有一次说成流量高峰、提了 set-replicas；规则本身不会这样（它要求两个比值都 ≥ 3）。没有这个标签（没配 signals / 没有请求量指标）不检查。

**规则的修法也走修法模板**（`diagnose.ruleFixTemplate`）：类别有模板、规则的修法是该模板的 plugin / op 时，用 `ai.BuildFix` 拼出 FixSpec（标签填的都是字符串：数量、整数范围、路径字符照样检查）；模板拒绝 → 结论保留、没有修法（只出报告，写明原因）。之后照旧：L 层、修法 / 症状一致性、按操作精度、插件的渲染检查。

**回放**：有 TSDB 的 fixture 回放时 `signals` 重新查（症状开始前 1h15m 在切片里：切片覆盖事件前 3h，§6.10）；没有 TSDB 的 fixture 不查（和 `recent_change` 一样，保留记录下来的标签）。之后收集的 fixture，症状快照里自带这些标签和文本。

### 6.14 Kubernetes API 的只读事实：Pending 的原因、Service 指向、HPA 上限（2026-12-03）

故障动物园的留出集（18 个改写自 ITBench 的场景，§11.1）第一次跑：有效 13 个里诊断类别只对 2 个。调度不了（PVC 不存在、
nodeSelector、反亲和）的几个，模型写的声明全是 `kube_pod_status_reason` 之类查不出值的查询，最后「没有通过复核的假设」；
kube-state-metrics 只说 pod 调度不了，**不说为什么**——原因在调度器写的 PodScheduled 条件和事件里。同样，Service 的
selector / targetPort、HPA 的 ScalingLimited 都不在指标里。这些都是**平台能确定地读出来的事实**。

**上下文插件 `kube_state`**（`internal/context/kubestate`，配置 `kube_state: {kubeconfig, context?, timeout?, lookback?, kubectl?}`）：
每个症状两次 `kubectl get`（只有 get；kubeconfig 必须显式给，用只读身份，从不用默认配置）——目标 namespace 的 pods /
replicasets / deployments / statefulsets / services / endpointslices / hpa / networkpolicies / pvc（`--show-managed-fields`：
要写入时刻）和 Warning 事件。读出的是**诊断时**的状态（不是症状开始时）；回放没有集群，不跑这个插件，用 fixture 里记下的标签 / 文本。

| 事实 | 来源 | 标签（规则用 `$label_…`） |
|---|---|---|
| 目标的 Pending pod、调度不了的 pod 和原因类别 | PodScheduled=False / Unschedulable 的 message：`pvc_missing` `pvc_unbound` `volume` `node_selector` `pod_affinity` `insufficient_resources` `taint` `node_unschedulable`，认不出 = `other` | `remedy_k8s_pending` `remedy_k8s_unschedulable` `…_unschedulable_known`（每个都有已知原因 = 1）`…_unschedulable_reasons` |
| pod 建不出来 | 最新 ReplicaSet 的 ReplicaFailure，没有时最近 10 分钟的 FailedCreate 事件：`quota` / `admission` / `other` | `remedy_k8s_create_failed` `…_create_failed_quota` |
| init container 崩溃 / 卡住（运行 > 2 分钟没完成） | initContainerStatuses + 命令（去掉像密码的值） | `remedy_k8s_init_blocked` |
| 容器因配置起不来 | CreateContainerConfigError 等 | （只在文本里） |
| 未声明对象（2026-12-07，`stray.go`；只在有 desired 时） | 活的 Deployment / StatefulSet / Service / CronJob / Job，名字不在渲染出的仓库状态里，**没有 ownerReference**（operator 的子对象、CronJob 生出的 Job 不算），且**没有任何 gitops applier 写过**（applier 写过但仓库删了 = 清理问题，不是手工对象）；kubernetes 默认 Service 除外。摘要：镜像、命令（脱敏、100 字符）、CronJob 的 schedule / 是否挂起、创建者（managedFields 里最早的 manager）。最多 5 个（其余写「+N」），每行 ≤ 200 字符摘要；近期（创建在 lookback 内）的先列，旧的只在近期有 stray 或别的异常时才列。**不并入 drift 标签**（drift 标签驱动 resync，stray 没有可 resync 的目标） | `remedy_k8s_stray`（近期个数）`…_stray_objects`（最多 5 个，`Kind/name` 用 `+` 连接） |
| 已调度但起不来的 pod（2026-12-07，`blocked.go`） | 主容器 Waiting 为 ContainerCreating（> 30s，或 kubelet 还没报容器）/ ErrImagePull / ImagePullBackOff / InvalidImageName / CrashLoopBackOff，附上次终止的 reason / exit code / message 和该 pod 的 Warning 事件（FailedMount / FailedAttachVolume / FailedCreatePodSandBox / Failed / BackOff）的 reason、次数、最后时刻、message；跨 pod 折叠（最多 4 组、每组 3 条事件、message 240 字符、整段约 1500 字符，脱敏）。之前这类 pod 不算「有异常」，k8s_state 一个字也不出 | `remedy_k8s_blocked`（pod 数）`…_blocked_reason`（`image_pull` `mount` `sandbox` `crashloop` `other`） |
| HPA 到顶 | 目标的 HPA：current ≥ max，且 desired > max 或 ScalingLimited=TooManyReplicas（min = max 而不需要更多不算） | `remedy_k8s_hpa` `…_hpa_max` `…_hpa_at_max` |
| Service 指错 | namespace 里每个有 selector 的 Service：selector 选不到 pod 而同名 workload 有 Ready pod（`selector_mismatch`）；targetPort 是 pod 没有的端口名（解析不了，`port_mismatch`）；targetPort 只是和 pod **声明**的端口对不上（没声明的数字端口、端口名 http 指到了另一个名字的端口）而 endpoints Ready → `port_suspect`，**只是信息**（2026-12-03：外部基准 AIOpsLab 的一个 chart 里 targetPort 8080 / 声明 8081，流量正常，原来把它算成指错、每个症状都指向它；声明的容器端口只是文档），要有「流量到不了」的证据才算原因（规则 `service-port-suspect`：同名 workload 收到的请求从 ≥ 0.05/s 塌到 < 10%）；同名 workload 缩到 0 / 没就绪（`backend_*`，不算指错）；**不久前改过**（managedFields 时刻在症状开始前 `lookback`（默认 2h）之内） | `remedy_k8s_svc_misrouted`（不久前改过、指错的个数）`…_names` |
| NetworkPolicy | 不久前改过的：选中哪些 workload、ingress 还允许谁、本 namespace 里哪些 workload 进不去 | （只在文本里） |
| DNS | 目标 / 其他 workload 的 dnsPolicy None + dnsConfig 的 nameserver | （只在文本里） |

**文档只在有异常时给**（文档 `k8s_state`）：健康的 namespace 不加任何文字（§6.13 的教训：和症状无关的文档让 qwen 在 db-down
上跑偏）。其他 workload 的问题也列（调用方的症状，原因常在被调用方：PVC 缺失的是 postgres，告警在 web）。文本最后一段写
怎么读：调度器的原因 → scheduling_failure（配额挡住也算）；Service 指错 → network_issue（被调用方健康、调用方全失败），和依赖
缩到 0 的 dependency_failure 区分；NetworkPolicy / dnsPolicy None 挡住依赖 → network_issue；init container 看命令。

**四条规则**（只在信号无歧义时；修法插件做不了的改动用 `manual`：结论 L1、没有 FixSpec → 只出报告，报告写明人要改什么）：

- `pod-unschedulable`（pod-not-ready / rollout-stuck）：目标有调度不了的 pod，且每个都有已知原因 → `scheduling_failure` L1。
  反例：原因认不出（other）、pod 已调度但 init 卡住。
- `pod-create-quota`（同上）：建 pod 被 ResourceQuota 拒绝 → `scheduling_failure` L1（改配额：通常是平台团队）。
- `service-misrouted`（可用性 / 延迟 / 新鲜度消耗、SLI 缺失、探测失败）：namespace 里有不久前改过、指错的 Service →
  `network_issue` L1（Service 定义的改动；词表的 network_issue 是 L0「外部原因」，这里由规则自己定层）。反例：依赖缩到 0。
  「不久前改过」是为了不把一个早就坏了、和这次症状无关的 Service 算进来。
- `traffic-spike-hpa-max`（和 traffic-spike-scale-out 同样的流量 + CPU 证据）：HPA 到顶 → `traffic_spike` L1，人工调大
  maxReplicas（改清单里的 replicas 会被 HPA 覆盖）。优先级 13 > traffic-spike-scale-out 12。

**诊断出的对象**（`diagnosis.target` / `rule/v1` 的 `target`，2026-12-03，来自 AIOpsLab 的反馈）：原因不在症状所在的对象上时（被调用的 Service 指错、依赖漂移 / 缩到 0），规则写 `target`（模板），诊断记下这个对象，报告写「原因所在的对象」——只出报告的实例没有提案，以前下游只能看到症状的服务。规则 drift-resync / service-misrouted / service-port-suspect 已写；AI 的结论只在平台按事实拼修法时（config_drift → resync 的对象）记下，模型自己不填（不改提示词）。

**规则的 `manual`**（`rule/v1` 新字段，和 `fix` 互斥）：一句模板化的人工改动。L0 不能写、L3 / L4 不能写（它们是 issue）。

**没有做成规则的**：init container 崩溃 / 卡住（等依赖的 init 是依赖的问题，命令错了才是配置问题，要读命令）、NetworkPolicy
（完整语义要看所有策略的并集、其他 namespace）、dnsPolicy None（自定义 resolver 可以是对的）——只给文本。

**不过拟合**：规则和文本只按 Kubernetes 的语义写（调度器的 message 格式、ReplicaFailure、Service 的 selector / targetPort 解析、
HPA 的条件），离线案例是合成的 `k8s-*`（命中 / 反例各有），留出集的场景和 fixture 不进回归集合。

**db_state（2026-12-07，`internal/context/dbstate`）**：数据库内部事实，来源是 postgres-exporter 的指标（只读 PromQL，走现有 prometheus source；平台不直连数据库，事实是 metric，所以「日志不能单独成立」天然满足，模型也能把同一条 PromQL 写成声明复核）。自定义查询在 `deploy/postgres-exporter-queries.yaml`（`remedy_pg_lock_wait_seconds` / `remedy_pg_long_tx_seconds` / `remedy_pg_sequence_remaining_ratio` / `remedy_pg_constraint_info` / `remedy_pg_trigger_info`，SQL 里已把引号字面量换成 `?`、截 120 字符），另用默认的 `pg_stat_activity_max_tx_duration`、`pg_stat_database_xact_rollback` / `_deadlocks`。约束 / 触发器的基线差异 = `现在 unless 现在 offset 基线`（新增）和反过来（消失）；基线时刻没有序列（exporter 当时没跑）→ 标签留空，不把「全部」当新增。读取时刻 = 评估时刻（晚于症状开始时）或症状开始，同一症状固定，回放的 TSDB 有这些指标就得到同一结果。文档 `db_state` 只在有异常时给（有锁等待 / 长事务 / idle in transaction ≥ 60s / sequence 余量 < 20% / 约束触发器有增减 / 死锁）；每段最多 5 行，整段约 350 token。标签 `remedy_db_seen` `…_lock_waiters` `…_lock_wait_max_secs` `…_long_tx` `…_idle_in_tx_secs` `…_seq_min_remaining` `…_seq_low` `…_constraints_added/_removed` `…_triggers_added/_removed` `…_rollbacks` `…_deadlocks`（空 = 没有数据）。限制：PostgreSQL 没有「约束违反」计数器，只能给回滚事务数（约束违反在其中）。没有 exporter 时每个症状只多两次查询。

**db_state 基线修正（2026-12-07，v5 错误分析 R2）**：① 基线比较按对象自己的标签 `on(table, name, def)` 匹配（`def` = 定义的短哈希，查询文件新增这个标签；旧查询文件没有它也能用）——exporter 的 instance / pod / job 标签随 pod 重建而变，原来整体比较时每个约束都「消失又新增」（v5 的 31 个 incident 全带「3 个约束新增并消失」）；② 同名对象在「新增」和「消失」两边都有 = 定义变了（recreated，标签 `…_constraints_recreated` / `…_triggers_recreated`）；③ 新增触发器和**规则**（`remedy_pg_rule_info`，`pg_rules`；`CREATE RULE … DO INSTEAD NOTHING` 会让每个 UPDATE 静默不生效）：标签 `remedy_db_rules_added/_removed/_recreated`；④ 回滚数带基线（同一窗口一个基线之前的值，重置和批处理本来就会留下几百次）；⑤ 现在没有 exporter 的序列、但基线窗口内有（exporter 挂了或它的查询正卡在要查的那把锁后面）→ 明确写 `db metrics unavailable`（文档 + 标签 `remedy_db_metrics_unavailable=1`），不当成「数据库没问题」；从来没有 exporter 的不写。

**workload_activity（2026-12-07，`internal/context/activity`）**：目标自己的工作量，补「Pod 健康、进程在跑，但做的事不对 / 做不动」。来源只读 PromQL（走现有 prometheus source），指标靠**约定**发现：请求族（spanmetrics / HTTP server / RPC，第一个对该目标有数据的名字）、`*_errors_total` / `*_failures_total` / `*_timeouts_total` 等失败计数、`*_processed_total` 等处理量、`*_lag` / `*_backlog` 积压；目标身份是派生的 `workload` 标签（pod 名折叠，否则 service_name / service / consumergroup / job 末段）。只在相对「平时那一小时」有异常（失败占比 +5 点且 2 倍、速率 ≤20%、失败计数 ≥3 次且 >2 倍、积压 ≥50 且 ≥2 倍）时出文档，最多 8 行，只有指标名和数字。不写死任何应用的指标名；测试用 AIOpsLab astronomy-shop 与 zoo storefront 两套夹具验证同一份代码两边都能找到信号。

**kube_state.without（2026-12-07）**：`kube_state.without: [blocked, strays]` 去掉「Pod 起不来的原因」（blocked）和「未声明对象」（strays）两块取证，其余照旧。只给同一个构建上做「证据开 / 关」对比用（zoo 的 `ZOO_EVIDENCE=off`）；默认全开，生产配置不需要写。

**namespace 以外（`fixes_2026_12_14.stray_cluster`，2026-12-14，默认关，需要 `kube_state`，`kubestate/cluster.go`）**（**2026-12-15 起默认开**，开关组删除，见 §6.35；**同日改为按数据类别**：`data_class: synthetic` 时照旧打开，production / personal 默认关、要在 `safety_policy.cluster_wide_reads: true` 明确打开，§7.4）：上面的事实（包括未声明对象）都只看目标的 namespace。两类 namespace 外的对象也能是原因：① 别的 namespace 里没人声明、症状前不久建的 workload / Job，它的 pod 占满节点，本 namespace 新建的 pod 调度不上（Too many pods / Insufficient …）；② 集群级的准入对象（ValidatingAdmissionPolicy 及其 binding、validating / mutating webhook 配置），症状前不久写过、namespace 选择器包含本 namespace，它拒绝本 namespace 控制器的写入（EndpointSlice、pod），而 pod 全都健康。打开后最多多三次只读的 `kubectl get … -A`（所有 namespace 的 workload；namespace 与 webhook 配置；准入策略与 binding），每次可以单独失败（RBAC、API server 没有 ValidatingAdmissionPolicy），失败的那部分就不给并记一次日志。外部 workload 用未声明对象的规则（没有 owner、没有 gitops applier 写过、不在 `kube-*`、创建在 lookback 内），因为别的 namespace 没有 desired state；**只在本 namespace 有因容量调度不上的 pod（`insufficient_resources`）时才读和列出**——这是它影响到别的 namespace 的唯一途径，也让别的团队每天建的对象不进无关的事件。准入对象谁写的都列（平台团队常用 kubectl apply），条件是近期写过、并且适用于本 namespace（binding 的 `matchResources.namespaceSelector` / webhook 的 `namespaceSelector` 按 namespace 的标签判断，空选择器 = 所有 namespace）。各最多 5 个，摘要截断并脱敏。标签只在打开时写：`remedy_k8s_foreign` / `…_foreign_objects`（`Kind/namespace/name`）、`remedy_k8s_admission` / `…_admission_objects`；文本行 `Foreign:` / `Admission:` 加一句读法。不改任何决定：stray_object 与 admission 本来就是 drift 看不到的位置（`driftBlind`），模型给 out_of_band 不需要漂移事实。关着时输出逐字节不变（测试）。

**被依赖的 workload 的变更（`fixes_2026_12_14.upstream_facts`，2026-12-14，默认关，`internal/context/upstream`）**（**2026-12-15 起默认开**，开关组删除，见 §6.35）：最近变更只看目标自己。故障来自目标调用的 workload（一个提交把数据库钉到不存在的节点、改了数据目录），而那个 workload 在窗口内自己没有告警时，只有调用方的 SLO 告警响：目标的事实是「仓库里没有改这个 workload 的提交」，模型看不到上游的提交，决定把 gitops_change 来源砍成 unknown。打开后（需要 `recent_change` 和 `workload_spec`）：从仓库渲染出的环境里找目标依赖的 workload——pod 模板里作为主机名出现的 Service（env 值、args、command，以及它引用的 ConfigMap / Secret 的值；Secret 的值只在内存里解析主机名，任何值都不输出，只输出 Service、变量名和对象名），再取这个 Service 选中的 workload；最多 2 跳、最多 3 个。对每个给出和目标同样的最近变更记录（仓库提交 + 之后的 rollout，沿用目标的 recent_change 设置），追加在 recent_change 文档后面；标签 `remedy_change_upstream_checked`（看过的）、`remedy_change_upstream`（仓库结论为 1 的，`none`）、`remedy_change_upstream_paths`（恰好一个时它的字段路径）。决定一侧（`decide.Facts.Upstream`）：目标自己没有被仓库支持的 rollout、但上游有提交 + rollout 时，模型的 gitops_change 不再被砍（字段路径要符合该位置，数据库内部 / 未声明对象除外），说明里写明来自上游；**但不撤销目标**——revert-change 撤销的是目标的历史，撤销上游的提交要由人做（或以后给 revert-change 一个 workload 字段），所以动作和来源为 unknown 时一样。

### 6.15 同一 namespace 里其他 workload 的错误 / 处理量（2026-12-03）

共用的依赖（数据库、队列、网络）出事时，告警常常只响在一个 workload 上，而事实在别的 workload 的计数器里。12-03 的 A/B：
一个 worker 到数据库的网络被隔断，症状开始时 `worker_errors_total` 在涨、处理速率为 0，TSDB 里都有，但上下文里没有；
两个模型都没去查（Sonnet 自己写了 "I did not check worker errors"）。

**上下文插件 `siblings`**（`internal/context/siblings`，配置 `siblings: {source, errors?, throughput?, exclude?, window?,
baseline?, gap?, max_metrics?}`）：按**名字的模式**找计数器，不认识任何应用：

| 事实 | 查询 | 时刻 |
|---|---|---|
| 有哪些计数器 | `group by (__name__) ({namespace=<ns>, __name__=~<errors>\|<throughput>, __name__!~<exclude>})`，最多 12 个 | 评估时刻 |
| 错误在涨 | 每个错误计数器 `increase(…[W])` 按 workload 求和（W = 评估时刻 − 开始 + 5m，5m–30m）；同一窗口在开始 − 15m 的值做对照；现在 ≥ 1 且 > 对照的 2 倍 | 评估时刻 / 开始 − 15m |
| 处理量塌了 | 每个处理量计数器 `rate(…[2m])` vs 开始 − 15m 之前 1 小时的每分钟速率的中位数；平时 ≥ 0.05/s 且现在 ≤ 平时的 5% | 评估时刻 / 开始 − 15m |

- 默认模式：错误 `.+_(errors|error|failures|failed|exceptions|panics)_total`，处理量 `.+_(processed|handled|completed|consumed|succeeded|jobs|messages|events|items|batches)_total`；
  排除基础设施的计数器（`container_*`、`kube_*`、`kubelet_*`、`node_*`、`prober_*`、`go_*`、`process_*` …：cAdvisor 的
  `container_memory_failures_total` 是缺页次数，永远在涨）。三个都可以配置。
- workload 从 pod 名推出来（StatefulSet `<名>-<序号>`、Deployment `<名>-<hash>-<5位>`、DaemonSet / Job `<名>-<5位>`，PromQL 的
  `label_replace`），告警的目标自己不算。
- 标签总是写（`remedy_sibling_errors` / `remedy_sibling_stalled`：workload 列表或 `none`）；**文档 `siblings` 只在有发现时给**
  （§6.13 的教训）。文本说明这是**其他 workload 的事实**，本身不是目标的证据：同时失败时去查它们共用的东西，用自己的查询声明；
  目标自己的信号能解释症状时，它们可能只是后果。
- 处理量的门槛是「塌了」（≤ 5%）而不是「下降」：已知场景的 TSDB 上冒烟，流量高峰时 worker 的处理量掉到平时的 9.6%（被挤压，
  不是依赖断了），db-down 时是 0。
- 回放：有 TSDB 时重新查（时刻都是固定的），没有时去掉（保留 fixture 里记下的标签 / 文本）。没有做成规则（只给 AI）。

### 6.16 集群外的改动：漂移检测和重新同步（2026-12-03）

有些故障不是仓库里的错，而是有人在集群里直接改了对象（`kubectl scale --replicas=0`、`kubectl edit svc` 改 targetPort、
`kubectl set image`），gitops 控制器没开自愈（或还没同步）。仓库是对的，改仓库没有用——12-03 的 A/B 里 Sonnet 明确排除了
set-replicas：「gitops already declares 2 replicas」。需要的修法是**恢复声明的状态**，而修法白名单里没有。

**漂移检测（确定性）**：`kube_state` 上下文在配置了 `workload_spec`（能检出并渲染 gitops 仓库）时，把 namespace 的**活对象**
和仓库**渲染出的这个环境的全部对象**（`gitops.RenderAll`，和修复插件同一套解析 / 渲染）逐字段比较（`kubestate/drift.go`）：

| 对象 | 比较的字段（只比仓库写了的字段：API server 的默认值不算漂移） |
|---|---|
| Deployment / StatefulSet | 集群里没有；`spec.replicas`（被 HPA 管的不比）；每个容器的镜像（`docker.io/library/` 归一）、resources 的 limits / requests（按数量的值比：0.5 = 500m）、liveness / readiness 的 httpGet path / port |
| Service | 集群里没有；selector；每个端口的 targetPort（没写 = port，Kubernetes 的默认） |

- **集群外加上的字段**（2026-12-04，`kubestate/drift_owned.go`）：逐字段比较只看得到仓库写了的字段，集群里加上的 nodeSelector /
  affinity / toleration / 环境变量 / 探针看不到。managedFields 记着每个字段是谁写的：**影响行为的字段**（仓库没写的副本数——经 scale 子资源或编辑手工改成了不是默认 1 的值，比如缩到 0；被 HPA 管的不算；pod 模板的 nodeSelector、
  affinity、tolerations；每个容器的 image、env（按变量）、resources（按数量）、liveness / readiness / startup 探针；仓库里没有的容器；
  Service 的 selector、仓库里没有的端口）由 gitops 应用者（`kube_state.appliers`，默认只有 GitOps 控制器：Argo CD、Flux；用 kubectl apply / helm 命令部署的环境要自己写上，
  一个都对不上时记警告）以外的 manager 写过 → 也是漂移，同样可以 resync。不算：status 子资源的写、HPA 管的副本数、
  `kube_state.ignore_managers`（默认 kube-controller-manager / scheduler / kubelet / apiserver）、默认值（API server 填的默认值没有 manager）、
  mutating webhook 在应用者自己的请求里加的（记在应用者名下）。已经按值比出来的不重复。注意：重新应用能不能**去掉**一个加上的字段
  取决于应用方式（替换 / 修剪的同步能，三方合并可能保留它从没声明过的字段）——差异里写明了，确认结果说了算。
- **先比值**：仓库写了的字段只按值比，和仓库一样就不是漂移，不管是谁写的（换应用者、CSA → SSA 只是转移了所有权）；manager 只用在仓库没写的字段上。
- **调度字段**：pod 模板上仓库根本没写的 nodeSelector / affinity / tolerations，不管是谁写的都算漂移（注入者和部署者用同一个 field manager 时 managedFields 分不出来）；仓库写了的 nodeSelector 按值比。集群自己加的容忍（not-ready / unreachable 的 NoExecute）不算。
- **最近**：对象最后一次写入（managedFields）在症状开始前 `lookback`（默认 2h）以内——集群外的改动在症状之前不久。早就漂移的列出来但不算原因。
- 标签：`remedy_k8s_drift`（最近漂移的对象个数）、`…_objects`，正好一个时 `…_kind` / `…_name`；文本（`k8s_state` 文档）：
  「Drift: Deployment api … replicas 0 (desired 2)」+ 怎么读（类别 `config_drift`，修法是重新同步，改仓库没用）。
- 回放不跑 `kube_state`（API 给的是「现在」），用 fixture 里记下的标签 / 文本。

**仓库没写的字段要显式去掉**（2026-12-04）：服务器端应用（Argo CD / Flux 的同步）会保留别的 manager 拥有的字段，所以重新应用去不掉集群外**加上**的字段（之前只是 kubectl 的 CSA → SSA 迁移碰巧去掉了）。kube_state 记下漂移对象上仓库根本没写的字段（`remedy_k8s_drift_undeclared`）；对这个对象的 resync 带上 `fields.remove`，gitops 插件同时给对象标上替换式同步（`REMEDY_GITOPS_REPLACE_ANNOTATION`，默认 Argo CD 的 `argocd.argoproj.io/sync-options: Replace=true`；别的控制器配自己的）。确认时经 kube_state 重读这个对象：告警停了但字段还在 → 止血（不是修好），字段真的没了才算修好（`outcome.verified` 里有 `k8s_state`）。
**和 `bad_deployment` 对账**（2026-12-04，`ai.ReconcileDrift`）：结论是 `bad_deployment`（上线引起的），而漂移检查同时发现这个 workload 在症状前不久被集群外改过（`remedy_k8s_drift_objects` 里有它）——这次「上线」没有经过流水线，仓库是对的，在 git 里回滚什么也不改。结论改成 `config_drift`、修法 = 重新同步这个 workload、不提 git 回滚的止血；理由里写明。规则和 AI 的诊断都经过这一步（在服务器拿到诊断之后）。仓库里的错误上线（这个 workload 没有漂移）仍是 `bad_deployment`。

**修法 `resync`**（gitops 插件，`internal/fixer/gitops/resync.go`）：平台对被观察的系统只读，唯一的写是 PR，所以「重新同步」也是一个
提交：在这个环境的 kustomization 里加一个**行内的策略合并补丁**，只给那个对象加注解 `remedy.io/resync: <提案 id>`（不加在 pod 模板上：
不触发滚动）。合并后自动同步的 gitops 控制器（Argo CD / Flux）同步新的版本，**把这个对象被改掉的字段全部放回仓库声明的值**；手动同步的
由审查人同步。同一个对象再次漂移 → 同一条补丁换成新的 id（新的版本才会触发同步），不加第二条。对象必须是这个环境渲染结果里有的（仓库没声明的
对象恢复不了 → 拒绝）；Helm 环境拒绝（没有通用的地方放对象的注解，报告写明请人手工同步）。和 `revert`（§6.3）一样只由平台从自己的事实提出，
**不在 AI 的修法白名单里**；AI 结论是 `config_drift` 时修法也由平台按漂移标签拼出（`ai.PlatformFix`，正好一个对象时）。

**规则 `drift-resync`**（优先级 16）：正好一个对象最近漂移、诊断时告警还在响 → `config_drift` L1，`resync` 那个对象；确认 = 触发告警
不再响（加上 §6.3 的 workload 健康、回退检测）。反例案例：两个对象都漂移（不猜）、只有早就漂移的、告警已经停了。高于 `service-misrouted`
（14，只出报告）：Service 被集群外改了时直接恢复；仓库里改错的 Service 没有漂移，照旧由 `service-misrouted` 出报告。

**缩到 0 没有告警**（`deploy/alerts/kube-scaled-to-zero.yaml`，2026-12-03，来自 AIOpsLab 的反馈）：kube-prometheus 的 KubeDeploymentReplicasMismatch 在 desired = 0 = available 时不响，一个依赖被 `kubectl scale --replicas=0` 只能从调用方的 SLO（如果有）看到。附带一条告警 `KubeDeploymentScaledToZero`：spec.replicas 现在是 0、一小时内还 > 0、并且有同名的 Service（有人要调它）；持续 2 分钟。已经 0 超过一小时（有意闲置）或者没有 Service（没有调用方）的不响。intake 的 kube-prometheus 预设把 `KubeDeployment*` 映射到那个 Deployment（rollout-stuck），漂移检查再分「集群外缩的（resync）」和「仓库里声明的」。动物园 `up` / `start` 时应用。在一份 live TSDB 上验证过：db-down（postgres 被缩到 0）期间命中，恢复后不命中。

**闸门照旧**：L 层（L1）、按操作的精度（`gitops/resync` 单独计数）、按提案 id 去重、拒绝记忆、每仓库 PR 上限、永不自动合并、插件的渲染检查。

**resync 的原因检查（`fixes_2026_12_14.resync_cause`，2026-12-14，默认关）**（**2026-12-15 起默认开**，开关组删除，见 §6.35）：resync 自带原因的定义——对象和仓库声明不一样的字段。修好（resolved）时再按 kube_state 的漂移检查看一次被同步的对象（`kubestate.Provider.DriftOf`，不论何时写的）：已经没有差别 → `verified` 加 `cause`，`verify.cure` 打开时 `cure` 记 `cause_removed`（而不是换了 pod 的 `rollout`）；还有差别或查不了 → 不加，说明里写出，其余照旧。只认漂移检查比较的种类（Deployment / StatefulSet / Service）和仓库声明了的对象，否则当作查不了（永远不把「没比较」当成「没差别」）。需要 `kube_state` 和 `workload_spec`。

**撤销提交的原因检查（`verify.revert_cause`，2026-12-16；2026-12-17 起有 `kube_state` 和 `workload_spec` 时默认开，见 §6.38）**：撤销提交（`revert-change`）以前永远没有原因检查——只有 resync 有（看 `Drifted`），所以撤销提交修好时 `verified` 不含 `cause`，`cure` 只能是 `rollout` 或空，学习一个案例都拿不到（2026-12-16 闭环试点：13 次修好，0 次可学）。打开后，撤销提交修好时再核对一次：出事的提交 = 诊断时看到的那个（`remedy_repo_commit`，workload_spec 写）；从仓库（撤销已合并）渲染工作负载在这次提交之前、这次提交时和现在的样子，从集群（kube_state，只读）取线上对象；这次提交改过的每个字段（`gitops.FieldPaths`）：仓库现在必须是提交之前的值（否则撤销的不是这个提交），线上对象里提交之前就有的字段必须回到旧值（允许 API 服务器补的默认字段），提交新加的字段必须不在或已经不是提交写的值（可以是 API 默认值）。全部满足 → `verified` 加 `cause`，`verify.cure` 打开时 `cure` 记 `cause_removed`；有残留或查不了（没有出事提交、撤销的是上游工作负载、这次提交还改了别的对象、字段太多、取不到线上对象）→ 不加，说明里写出，其余照旧。别的修法不受影响。比较在 `internal/fixer/gitops/revertcheck.go`，接线在 `internal/server/revertcause.go`；内核只多了两个字段（`verify.go`）和一行调用改名（`causeGone` 分派 resync / 撤销提交，在 `discriminate.go`）。需要 `kube_state` 和 `workload_spec`。

### 6.17 日志作为证据（2026-12-03）

有些原因只在日志里写着：密码错了（认证失败）、连不上谁、启动时哪个配置读不了。12-03 的 A/B 里 Sonnet 对错误密码的场景说
「web exposes no DB or pool metrics and nothing shows which dependency fails」。但**日志是应用写的，想写什么都行**（包括看起来像指令、
像「正确诊断」的文字）——所以原来的规则不变：**只靠日志字符串的结论永远不成立**。

**来源 `logs`**（`internal/source/kubelogs`，配置 `logs: {kubeconfig, context?, kubectl?, timeout?, tail?, lines?, ai?}`）：只读的
`kubectl get pods` + `kubectl logs --tail=N`（kubeconfig 必须显式给，只读身份：get / list pods、get pods/log）。一个 workload 最多读 3 个 pod
（重启 / 等待 / 没就绪的优先），每个容器最近 `tail`（默认 50）行，**重启过的还读上一个实例**（`--previous`：崩溃之前写了什么）。pod 按
Kubernetes 生成名的规则归到 workload（`web` 不会读到 `web-gateway-…`）。一次诊断里同一个 workload 只读一次（缓存 1 分钟）。

- **脱敏**：任何东西离开这个包之前（给模型、写报告、进 fixture）先遮掉像密钥的字符串：回归 fixture 的脱敏（PEM 私钥、常见 token 格式、
  URL 里的密码、`key: value` 行）加上行内的 `password=… token: … api_key=…`、`Authorization: Bearer/Basic …`、连接串的 `Password=…`；每行最长 300 字。
- **AI 的查询**：`logs:<namespace>/<workload>[/<container>]:grep:<regex>`，值 = 匹配的行数，文本 = 第一条（已脱敏）。表达式都以 `logs:` 开头：
  复核时一个假设**成立的声明如果全是 logs: 声明，不采纳**（原来 bundle 的规则，现在对实时日志同样适用），模型被告知要加一条指标 / Kubernetes 的声明。
  不带时间（日志是最近的行，不是时间序列）。`logs.ai: false` 只给文档不给查询。
- **文档 `logs`**：目标的容器重启过、在等待、或最近的行里有像错误的行时，给每个容器最后 `lines`（默认 15）行；开头写明是**不可信的文本**、
  不能单独作为证据；进入模型前照旧剥离像指令的行（§9）。健康而安静的目标不给文档（§6.13 的教训）。
- **标签**：`remedy_log_seen`、`remedy_log_error_lines`、`remedy_log_auth_failures`（通用的认证失败写法：password authentication failed、
  access denied for user、invalid credentials、401 unauthorized…，不写任何产品名）。
- **规则 `auth-failure-manual`**（优先级 11）：认证失败的行 ≥ 1，**而且**指标 / 状态上目标在出问题（最近 15 分钟有重启或没就绪的 pod，或触发
  告警还在响）→ `auth_credential_failure` L1（2026-12-04 起单独的类别；之前归到 `crash_loop_bad_config`），**manual**：人检查凭据（Secret / 配置）和对方的账号是否一致；平台看不到也不改 Secret 的值。只出报告，
  不开 PR——日志只用来把原因缩小到「凭据」。反例案例：只有日志（没有重启、告警已停）、崩溃但没有认证失败的行。
- 回放不跑（日志是「现在」的），用 fixture 里记下的标签 / 文档。Loki 等日志后端没有做（同一个接口可以加：只要表达式以 `logs:` 开头、脱敏在来源里做）。

### 6.21 追踪作为证据（2026-12-04，`source/traces`）

**问题**：应用不导出按服务的延迟 / 错误指标时，被调用方的故障（网络延迟、丢包）在指标里只表现为调用方的探测失败，平台定位不到调用方以后。追踪（Jaeger / Tempo）里每一跳都有耗时和错误。

**形状**：和日志一样是一个环境插件，默认关，只读。

- **配置**（`remedy.yaml` 的 `traces:`，没有这一节 = 没有追踪）：`type: jaeger | tempo`、`url`、`timeout`（默认 10s）、`window`（默认 5m：求值时刻之前多久的追踪）、`limit`（每次最多取多少条追踪，默认 200）、`ai`（模型能否查询，默认 true）。认证走 URL / 环境变量，不进仓库。
- **读法**：Jaeger `GET /api/traces?service=&start=&end=&limit=`（返回 span 和 process）；Tempo `GET /api/search?tags=service.name=…&start=&end=&limit=` 再按 ID `GET /api/traces/<id>`（OTLP JSON）。只 GET；超时、条数、响应大小都有上限。两种后端解析成同一个内部形状：span（服务、父 span、耗时、是否出错：`error=true` 或 `otel.status_code=ERROR` 或 HTTP 状态 ≥ 500）。
- **表达式**（source `traces`，数值结果，和 PromQL 声明一样的期望 `> 0.5`、`< 0.01`，平台用同一个表达式自己再查一次来复核）：
  - `traces:<service>:p50|p95|p99` — 这个服务的 server span 耗时（秒）；
  - `traces:<service>:error_ratio` — 出错的 span 占比；
  - `traces:<caller>-><callee>:p95|error_ratio|calls` — 一跳：父 span 属于 caller、子 span 属于 callee 的调用；
  - 服务名只能是 `[a-z0-9._-]`，不接受任意查询语言。
- **给 AI 的文档 `traces`**（只在有数据时）：症状服务里失败的请求（出错的、最慢的 10%），按跳汇总：每一跳的次数、p95、错误率，按「这一跳占了多少耗时 / 错误」排前 5。没有追踪数据就写「没有数据（不是没有故障的证据）」。
- **定位**：`traces:a->b:…` 和 `traces:b:…` 都点名 `b`，`dependency_failure` 的依赖检查（§6.19）和证据对象（`EvidenceTarget`）认它。追踪声明和指标声明同等对待（不像日志那样「单独不够」）：是平台自己算出来的聚合，不是应用自己写的文字。
- **不做**：写任何东西；按追踪内容执行任何指令（span 属性当不可信数据，只取服务名、耗时、状态）；回放（fixture 里没有追踪，回放时这个 source 不存在，声明复核不了 → 和别的不可用 source 一样）。
- **测试**：Jaeger / Tempo 的假 HTTP 服务（固定 JSON），表达式解析的边界，跳的归属（父子跨服务），错误判定，复核路径（同一个表达式两次结果一致），配置缺省为关。
### 6.18 级联：先诊断根因、下游先等、并行诊断（2026-12-04）

一个故障在 namespace 里引起 10–15 个下游告警（每个调用方各自的 SLO 消耗），各开一个事件。按到达顺序一个一个诊断时，根因事件排在后面，每个下游诊断都是一次模型运行，结论最多是「依赖坏了」。三件事，都不丢事件：

- **顺序**：像根因的先诊断——症状是对象状态的（crash loop、not ready、rollout / 副本、Job 失败、target down、卷、CPU 限流、节点）在纯服务级症状（SLO 消耗、SLI 缺失、黑盒探测）之前；诊断已经把原因放到某个对象上（`diagnosis.target`、`config_drift`）的事件也算根因候选，那个对象上的事件排在调用方之前（已知的依赖先于调用方）；同类里开始早的在前。漂移要等上下文（kube_state）取到才知道，所以只在诊断之后起作用。
- **等待（hold，默认开）**：同一 namespace、开始时间相差 `cascade.window`（15m）以内有一个未结束的根因候选（还在诊断 / 修 / 确认，只出报告模式下告警还在响），纯服务级事件先不诊断，记下 `remedy.held_by`。等的期间告警消失 → 关闭为「随根因恢复」（不调用模型、不写经验库）；根因结束了（修好、止血过一次、被拒、无效）或从事件创建起超过 `cascade.hold_timeout`（10m）→ 照常诊断。超时保证猜错时（同一 namespace 里同时发生的独立故障）另一个故障也会被诊断，最多晚 `hold_timeout`。对象状态类事件从不等待。
- **持续接纳**（2026-12-04）：一轮的诊断不是一批定死的。worker 从按根因优先排好的队列里取；只要还有诊断在跑，每 `diagnosis.rescan`（默认 20s）重新扫一次告警，新开事件、重新排队——一轮进行到一半才响的根因候选排到所有**还没开始**的症状事件前面，并让同一 namespace、时间窗里还没开始的服务级事件等它。正在跑的诊断不取消。一轮诊断最多 `diagnosis.pass_max`（默认 30m，硬上限，`remedy once` 也是）：到时不再接纳，还在跑的诊断取消，事件留在 diagnosing，下一轮重来。`serve` 在两轮之间也每 `rescan` 看一次：有没有开着的事件对不上的新告警（或 webhook 送来的），有就立刻开始下一轮。
- **并行（`diagnosis.workers`，默认 1）**：最多 N 个诊断同时进行（上下文 + 诊断器）；诊断之后写经验库、报告、fixture 的部分一个一个来。每个诊断的模型调用按它自己的 context 记账（`ai.WithCallRecord`），并行时也不会算到别的事件头上。提案仍然一个一个提，加**对象锁**：另一个事件的修法正在途中（PR 开着 / 已合并 / 确认中）而且改的是同一个对象（`proposal.target`）时，这个事件留在 diagnosed，下一轮再提。闸门和按类别的准确率统计不变。

### 6.22 动作策略档位（2026-12-10）

实验环境（合成数据）里要把动作策略放开，又不能让真实环境的行为跟着变。按原则 8，限制做成**按数据分类可配置的策略**，不做「AI 专用的低权限」；默认保守。

- **配置**（`remedy.yaml` 顶层，`internal/server/tier.go`）：`data_class: synthetic | personal | production`（这个实例看到的数据，缺省 production）；`action_policy: {tier: default | lab}`（缺省 default）。
- **实验档的三个前提**：`tier: lab` 必须同时有 `lab: true`、`data_class: synthetic`、`mode: pr`，缺任何一个都拒绝启动（错误信息列出缺的项）。每次构建记一条 WARN；实验档做的每个决定（把环境变量值的改动算作漂移、因此提出的重新同步）各记一条 WARN，只写对象和变量名，不写值。
- **组件的数据分类不能比顶层更宽**（synthetic 最宽，production 最窄）：写了顶层 `data_class` 时，`regression.data_class` 必须和它一样或更窄，否则拒绝启动；`regression.data_class` 不写时取顶层的值。没写顶层 `data_class` 的旧配置不比较，`regression.data_class` 照旧必须是 synthetic / personal。
- **默认档不变**：`internal/decide` 的 `Tier` 类型；`Policies`、`humanWheres`、`configWheres`、`revertable`、`Expected` 原样就是默认档。`Decide`（`Input.Tier`）、`Expected`、`PlatformFix` 都带档位，三个调用点（AI 诊断的轴、AI 诊断的平台修法、规则诊断）传入。全组合快照（类别 × 位置 × 来源 × 有无修法 / 修法模板 × 模板模式 × 提交事实，以及类别 × 层 × 漂移事实；`internal/decide/testdata/default-tier.snapshot.gz`，在引入档位之前的主线上生成）固定默认档的输出，逐字节比较。
- **实验档只写一张差异表**（`decide.TierDiff`，不列的都和默认档一样）：

| 差异 | 默认档 | 实验档 |
|---|---|---|
| 环境变量值在集群里被改（`EnvValueDrift`） | 只当证据（§6.16 之后的 `remedy_k8s_env_changed`、「Env changed live」一行），不算漂移，不重新同步，只出报告 | 仓库声明的字面值（`value:`，不是 `valueFrom:`）在集群里不一样或没设，算这个 workload 的漂移（差异只写变量名；「最近」的判法和别的字段相同）；正好一个对象漂移时走现有的重新同步（规则 `drift-resync` / `PlatformFix`）；标签 `remedy_k8s_drift_env` = 这样的差异个数（只在实验档、只在有时写） |

  底线：重新同步只写对象上的注解，不写任何值；值的显示规则不变（两边都像无害值——数字、时长、大小、true/false——才在 Drift 一行里显示，否则不显示）；口令 / 密钥类的值在标签、修法、日志里都不出现；引用（`valueFrom`）永远不按值比较，仍只当证据。没有环境变量改动的事件（例如对照题「无害的现场对象」：只给 Deployment 加注解、建 ConfigMap、跑成功的 Job）在两个档位下标签和文字逐字节相同，不触发动作。默认档的 `PlatformFix` 见到 `remedy_k8s_drift_env` 也不重新同步（默认档的提供者不会写它，这是第二道防线）。
- **事件记录**：每个事件记录写 `policy_tier`（default / lab，第一次写入时的档位，之后不改）。评分器以后按它选答案的列，读不到就报错，不猜（评分器这次不改）。
- 以后的阶段（卷漂移、加副本的新信号、撤销服务对象 / 网络策略的提交、新执行部件）各自往差异表里加一行，默认档不动。

### 6.23 故障的定义：SLO 就是用户影响；实验里的检测闸门（2026-12-10）

**定义。** SLO 是「用户可接受的服务水平」的定义，不是用户影响的估计。所以：SLO 不触发 ⇒ 对用户没有不可接受的影响；用户受到不可接受的影响 ⇒ SLO 应当触发。

- **故障** = 触发 SLO 类告警（`ErrorBudgetBurn`、`SLOMetricAbsent`）的问题。这是平台应当处理的对象，评测的分母只算故障。
- **隐患** = 只触发原因级告警（`KubePodNotReady`、`KubePodCrashLooping`、`KubeDeploymentReplicasMismatch`、`CPUThrottlingHigh`、`KubeJobFailed` 等）、SLO 没有响的问题（典型：新实例起不来、旧实例还在服务；后台任务失败但用户没受影响）。人也无法靠用户影响发现它们，所以不进分母：平台做到了算加分，做不到不扣分，单独报告。

**两个推论。**
1. **用户确实受影响而 SLO 没响，按定义是 SLO 的缺陷（监控缺口）**，不是隐患：登记并由 SLO 一侧补（加 SLI、调阈值），不得在评测里默默排除。否则「没触发 SLO 就不算」会把监控漏报悄悄变成「不算故障」。
2. **「SLO 覆盖了多少故障」不是对故障计数的比例，而是设计问题**：把用户旅程的清单与 SLO 清单对照审查（每个关键旅程有没有 SLI），缺口登记。覆盖率的目标因此是旅程的完备，而不是事后数出来的比例。

**检测时延与实验闸门。** 真实环境里，故障被 SLO 发现可能要很久；实验不能等那么久。实验约定：**注入之后 5 分钟内 SLO 类告警必须触发，否则这个场景不算故障场景**（不进故障分母，按隐患或「SLO 不适用」处理）。判定用不带模型的有效性检查里实测的告警，而不是出题人的预期。每个场景记录注入时刻与第一条 SLO 告警的时刻，报告检测时延的分布，并在对照场景上报告 SLO 误报。

**测量（2026-12-10，动物园 9 个 SLO：网页的可用性、延迟、黑盒探测，接口的可用性、延迟，订单的受理、延迟、新鲜度）**：开发集 19 道故障里 12 道每次都触发 SLO 类告警，首次触发距注入 100–329 秒（中位 140 秒）；其余 7 道只触发原因级告警；4 道对照场景无任何告警。已知没有 SLO 的用户旅程：后台报表等定时任务。

### 6.24 把正确结论变成错误动作的平台机制：四个开关（2026-12-14）

> 2026-12-15 起 origin / stray_over_drift / drift_memory 默认开，`fixes_2026_12_14` 一节删除；`revert_only_cause` 改名 `action_policy.revert_only_cause`（仍默认关）。见 §6.35。下面是当时的记录。

对一批运行逐条看「模型说对了、平台却做错了」的地方，找到四类平台侧的机制。每一类都是一般机制，不针对某道题；全部在开关后面，默认关，关时输出逐字节和以前一样（`decide` 的全组合比较、各包的关闭路径测试）。

**配置**（`remedy.yaml`）：

```yaml
fixes_2026_12_14: {origin: true, stray_over_drift: true, drift_memory: true}   # 三个独立开关，缺省全关
recent_change: {source: prometheus, baseline_markers: ["Remedy-Baseline: {namespace}"]}   # 空 = 关；要 workload_spec
```

1. **来源检查（`origin`）**
   - **上线只看运行中的容器**：最近改动从 `kube_pod_container_info` 读；一直起不来的 pod（调度门、选不到节点、配额拒绝）没有容器，于是「提交之后没有上线」，提交就不能是来源。开关打开后也从 pod 模板读：回看窗口里新建的 ReplicaSet（Deployment / Argo Rollout：新模板才有新 ReplicaSet，扩缩容和重启 pod 不算），或 StatefulSet 回看窗口里第一次出现的 update revision。没有容器启动、但模板改了 → `remedy_change=rollout`（模板在那个时刻改了、它的 pod 没跑起来）；`decide` 当作上线（`Rollout`），不当作镜像改动（没有回滚目标）。
   - **调度位置的修法面不全**：只有前几个字段。打开后是 Kubernetes PodSpec 里调度器读的全部字段：nodeSelector、nodeName、affinity、tolerations、topologySpreadConstraints、schedulingGates、priorityClassName、priority、preemptionPolicy、schedulerName、runtimeClassName、overhead、resourceClaims、resources、volumes（加 replicas）。提交只改了其中的字段时，调度故障的来源可以是这个提交（回退、部分回退用同一个面：`decide.FixSurfaceIn`）。
   - **引用配置的检查越过了位置**（**2026-12-15 已删除**：`recent_change.config_refs` 整个删除，见 §6.34；下面是历史）：`recent_change.config_refs` 发现引用的 ConfigMap / Secret 在提交之后被改过时，来源一律变成 unknown——包括提交根本到不了的位置（数据库内部、依赖、仓库没声明的对象）和提交的字段不在这个位置修法面里的情况。打开后只在提交能解释这个位置（`commitFits`）时才这样；否则提交不是这个位置的仓库事实，照常走第 3 步（模型的来源 + 事实检查）。提交能解释的位置照旧 unknown（反例测试）。
2. **游离对象压过漂移（`stray_over_drift`）**：漂移规则（`drift-resync`）把对象恢复成仓库声明的状态；如果这个漂移是一个仓库没声明的对象（定时任务、手工建的 workload）写的，它下次运行又改回去：重新同步回退，然后止血。打开后 kube_state 找出这样的对子：游离对象在运行（没暂停的 CronJob、Job、有副本的 workload），在漂移被写入之前就存在，而且它运行的内容（命令、参数、字面环境变量）以 Kubernetes 对象的形式点名了漂移的对象（`deployment/api`、`scale deployment api`、API 路径 `/deployments/api/scale`；只是调用同名服务的 URL 不算）→ 标签 `remedy_k8s_stray_drives`（`<游离>><漂移>`）和 k8s_state 文档里的一行。有这个对子时：规则的重新同步改成结论 `stray_object`、只出报告、目标是游离对象（人先删它和它的权限）；`decide.PlatformFix` 不为这个对象拼重新同步；`ReconcileDrift` 也不给修法。点名别的对象的游离对象不改变任何东西（反例测试）。
3. **漂移事实的时间差（`drift_memory`）**：一个事件的重新同步刚把对象放回去，另一个事件（同一个故障，pod 还在崩）这时取快照，看不到漂移，模型的 out_of_band 没有事实支持，变成 unknown。选了最简单的正确办法：kube_state 记住最近看到的漂移（每个 namespace，回看窗口内）；一个看到过漂移的对象现在和仓库一致，而且**在这个症状开始之后**被写过（那次恢复）→ 「刚恢复的漂移」（`remedy_k8s_drift_restored`、`…_objects`，文档一行）。`decide` 把它当作 out_of_band 需要的漂移事实，从不据此重新同步（对象已经回去了）。症状开始之前就恢复的（上一个故障、测试床的复位）不算。等待漂移事实出现的方案不用：漂移已经消失，等不来。
4. **测试床自己的复位不是最近的改动（`baseline_markers`）**：测试床每次复位都可能提交一次、再重启所有 workload；平台把它看成「提交改了这个 workload，之后上线了」。运维写一组标记行；提交信息里有一行和某个标记相同（`{namespace}` 换成目标的 namespace：一个仓库里的几个环境各自标记）的提交表示「这个环境此刻是基线」。症状开始前最新的这种提交切断历史：它和它之前的提交不是最近的改动（提交标签为 `none`），最近改动的回看窗口也截到它（复位里的重启、上线不算），文字里写明。同一个截断也用在目标以外的 workload 上（2026-12-17 修）：上游 workload 的最近改动（`upstream`）和依赖定位的嫌疑 workload（`deploc`）用目标的基线切断提交和回看窗口——环境是整体复位的，目标的基线也是它依赖的 workload 的基线；以前它们固定回看 2 小时，上一题留在共用 gitops 仓库里的提交被当成上游的病根（12-15/16 动物园 73 次）。StatefulSet 的修订按配置的回看窗口读、再按基线截，基线后不到 2 分钟的修订不再被"窗口开头就有"的宽限吃掉。没有标记或找不到标记提交：不变。

**动物园**：`ZOO_GEN2_FIXES=on`（或逗号列出 `origin`、`stray_over_drift`、`drift_memory`、`baseline`，一次比一个）。`baseline` 让渲染的配置带上 `baseline_markers: ["Remedy-Baseline: {namespace}"]`，runner 在每次复位结束（告警安静、事件删除之后）提交一个空提交，带 `Remedy-Baseline: <这条线的 namespace>`。

**合约**：`remedy_change` 多了值 `rollout`（只在开关打开时出现；contract 包的注释由主线更新）。

**只回退原因本身（`revert_only_cause`，2026-12-14，`fixes_2026_12_14.revert_only_cause`；2026-12-17 起有 `workload_spec` 时默认开，见 §6.38）**：用户的决定：一个提交如果只是原因的一部分，或者只是造好了条件，平台不自动回退它，只出报告。动物园里的例子：提交同时加了一个无关的 `debug` sidecar、改了 worker 的 `env[TX_TIMEOUT]`（或 `envFrom`）和 `shareProcessNamespace`；worker 的环境变量出问题时，回退整个提交也拿掉了 sidecar，滚动重启让 pod 碰巧「恢复」。打开后，来源是 gitops_change、本来会回退（`revertable`，而且不是只靠被依赖 workload 的提交）的结论，满足下面任一条就改成只出报告（`decide.ReportOnly`：不回退，模型填的模板修法也不提，规则和模型路径都一样经过 `Decide`）：(a) **多余的改动**：提交里部分回退会撤销的路径（`FaultRelated` 为真的，就是部分回退不保留的那些），有一条不在诊断位置的修法面里——回退撤销的比原因多；对单个容器自己字段的位置（startup_config、runtime_config、credentials、probe、image、code），整个容器的增删（`containers[X]` / `initContainers[X]`，后面什么都没有）算在修法面外，pod 级的位置对整个容器的理解不变。部分回退本来就保留的改动（`shareProcessNamespace`、`strategy` 这类和故障无关的字段）不算。(b) **只是条件**（2026-12-15 起不再靠 `recent_change.config_refs`：`revert_only_cause` 打开时平台自己跑引用配置的检查，只写标签、只用于这一条，见 §6.34；**只在目标读到的配置可能是原因的位置**——startup_config、runtime_config、credentials——才适用，调度、镜像、探针、资源等位置上被引用的配置不是原因，这一条不触发（动物园 g2-worker-scheduling-gate-left：提交加了调度门，是全部原因，worker 引用的 Secret 确认不了，以前因此只出报告；现在照常回退）；触发时理由写明是 `revert_only_cause` 的"提交可能只是造好了条件"，`ai.revert-only-condition`；(a) 也有自己的理由 `ai.revert-beyond-cause`（2026-12-15）："撤销提交会撤掉原因以外的改动，插件能撤销但超出了原因"，不再说"没有插件改得了这里"）：引用配置的检查（`recent_change.config_refs`）没有确认目标读到的配置就是这个提交留下的（`configNotFromRepo`：被引用的 ConfigMap / Secret 在提交之后在仓库外被写过，或无法确认）——提交只造了条件，值来自外面。拿不准就只出报告：不知道提交的字段路径（没记录，或列表被截断），或者路径里有 `…` / `(object)`（说不出改了什么）时，也只出报告。只靠被依赖 workload 的提交的结论本来就不回退，不受影响。来源的判断不受这个开关影响（只管动作；(b) 的情况在开着 `config_refs` 时来源本来就已是 unknown）。关着时逐字节不变（全组合比较）。

**同一段里另外三个开关（检测缺口，2026-12-14）**：`stray_cluster`（namespace 以外的未声明 workload 与集群级准入对象，§6.14）、`upstream_facts`（被依赖的 workload 的变更，§6.15）、`resync_cause`（resync 自带的原因检查，§6.16）。它们补的是「证据到不了模型 / 决定」和「修好的记录说不出原因去掉了」，不改 decide 的开关（`decide.Fixes` 不含它们）；同样默认关、关着逐字节不变。zoo 用 `ZOO_GEN2_FIXES` 点名打开（`on` 不含它们）。

### 6.25 依赖定位：从告警的 workload 往下走依赖图（`dep_localization`，2026-12-14，默认关，`internal/deploc`）

**缺口。** gen2 的不用模型路径里有一类固定的失分（每个条件 8 次）：真因是告警 workload 所依赖的上游 workload（一个提交把数据库钉到不存在的节点、数据库缩到 0、镜像拉不下来），而上游自己没有事件；只有调用方的 SLO 告警响，诊断要么没有结论，要么把原因放在告警的 workload 上。§6.15 的 `upstream_facts` 只把上游的变更事实交给模型和决定，不出结论；不用模型时什么也不变。

**做法（一致性诊断，单故障假设）。** 业界的拓扑定位（MicroRCA：在服务 / 主机的属性图上取「异常子图」再排序）和 Reiter 的「从第一原理诊断」（诊断 = 和观测一致的最小故障集合）合起来，在依赖图上就是：告警的 workload 不健康（它告警了）；一个不健康的节点，如果它依赖的（直接或间接）都健康，它就是告警最深的解释。不做排序打分（PageRank 一类需要调参、给不出「弃权」），只在唯一时下结论：

- **图**：`upstream.BuildGraph`（#163 的发现方法扩展成整张图：pod 模板里 env 值、args、command、引用的 ConfigMap / Secret 的值里作为主机名出现的 Service → 它选中的 workload；Secret 的值只在内存里解析主机名，不输出）。保留全部边（扇入、环），记录每个节点经由哪些 Service 被访问；选不中任何声明的 workload 的 Service（ExternalName、手工 endpoints）是**外部依赖**节点。上限 `max_depth`（默认 4 跳）、`max_nodes`（默认 12，含目标）；没展开的节点记下来。
- **健康**（只读，一次 `kubectl get deployments,statefulsets,daemonsets,pods,services,endpoints`；有 `source` 时再两条 PromQL）：仓库声明了但集群里没有（`missing`）、期望副本 0（`scaled_to_zero`）、Ready < 期望（`not_ready`）、pod 调度不了 / Pending、容器 CrashLoopBackOff / 拉镜像失败 / 配置错误、症状开始前 5 分钟以后的重启（更早的重启是复位，不算）、它的 Service 没有 Ready 地址（`no_endpoints`）；kubelet 探针失败计数在涨（`prober_probe_total{result="failed"}`）、有告警在响（`ALERTS`，按 deployment / statefulset / daemonset 标签，其次 pod 的属主，其次 workload / app / service 标签名字是图里的节点）。外部依赖：有 Endpoints 对象就按 Ready 地址数，否则「看不到」。
- **定位**（`deploc.Localize`，纯函数）：强连通分量把环显式化；不健康的分量里，可达范围内再没有不健康分量的是候选。正好一个候选、它只有一个不健康成员、不是目标、它下面（可达的）所有节点健康可见、都展开过 → **嫌疑**（`suspect`）。否则弃权：两个以上候选（`tie`）、候选分量里两个以上不健康成员（`cycle`）、下面有看不到的外部依赖（`unobserved`）、下面没展开（`bounded`）、最深的就是目标自己（`self`）、目标不依赖任何东西（`no_deps`）、仓库里没有目标（`no_graph`）、读不到集群（`no_health`）。中间节点看起来健康（只检查进程的 readiness 探针）不阻止结论，记在 `remedy_deploc_healthy_on_path`，把握从 0.9 降为 0.7。
- **嫌疑的变更**：有 `recent_change` 时，对嫌疑做和目标自己一样的最近变更查找（`upstream.WorkloadChange`：仓库提交 + 之后的 rollout）。

**输出。** 标签 `remedy_deploc`（上面的结论之一）、`_suspect`（`<Kind>/<名字>`）、`_path`、`_signals`、`_unhealthy`、`_candidates`、`_healthy_on_path`、`_change` / `_commit` / `_paths`；文档 `dependencies`（注解 `remedy.dependencies`：边、每个节点的健康、定位、嫌疑的变更记录；只有名字和信号，不含值），有模型时也交给模型。

**结论（`deploc.Stage`，只在不用模型的路径：规则都不命中、而且没有配置模型时；接在诊断流水线上（§6.29，`diagnose.FuncStage`）——按顺序问各个不用模型的阶段，第一个下结论的为准，全部弃权或列表为空时和以前逐字节相同）。** 嫌疑 → 一个规则式的诊断（`by: rule`、`rule: dep-localization`）：`diagnosis.target` = 上游 workload（级联把它当作根因候选，§6.18），原因写明「告警的 workload 经由某条路径依赖它，告警是它的症状」；位置 = 嫌疑自己的信号能说明的位置（调度不了 → `scheduling`，拉镜像 → `image`，容器配置错误 → `startup_config`），否则 `dependency`（`where: caller` 时一律 `dependency`，即从调用方看的位置）；来源 = 嫌疑的仓库结论为 1 而且提交的字段在这个位置的修法面里 → `gitops_change`（来源依据 `repo`），否则 `unknown`；词表 v0.2 以上写 `culprit_object`。**只出报告**：没有修法、没有止血，绝不作用于告警的 workload。弃权时诊断和没有这个开关时逐字节相同。

**缺口（记录，不改冻结的合约）**：上游有提交时最直接的修法是撤销那个提交，但 `revert-change` 只撤销提案目标的历史，提案目标对这个操作永远是症状的 workload（`propose.ChangedTarget` 只为 `resync` 改目标），插件也不接受任何指定 workload 的字段。所以不提撤销，理由里写明「上游提交 X 要由人撤销」。要自动化需要：`revert-change` 接受 `kind` / `name` 字段（和 `resync` 一样），`ChangedTarget` 对它也改目标，允许列表按上游的位置检查——属于 propose 一侧的改动，另提。

**配置**：

```yaml
dep_localization: {source: prometheus, max_depth: 4, max_nodes: 12, where: suspect}   # 写了这一段 = 开；需要 kube_state 和 workload_spec: true
```

**动物园**：`ZOO_NOAI_FIXES=deploc`（或 `on`），只加上面这一段 `dep_localization: {source: prometheus}`；不设 / `off` 时配置逐字节不变。

**测试（离线）**：链、扇入、扇出平局、环（全不健康 / 只有一个不健康 / 经过目标）、自己不健康但依赖也不健康、外部依赖（看不到 / 没有地址 / 不在嫌疑下面）、没展开、没有依赖、没有图、读不到集群、Prometheus 失败；嫌疑的提交与修法面；结论只在没有模型、没有规则命中时出现，弃权逐字节不变。

**局限**：图只来自仓库里写成主机名的 Service（代码里写死的地址、服务网格、DNS 以外的发现方式看不到；同名 Service 跨 namespace 不跟）；健康是诊断时刻的快照，回放不跑它（和 kube_state 一样）；单故障假设——两个独立故障同时发生时是平局或误指，靠弃权和级联等待超时兜底；外部依赖只在有 Endpoints 时可见。

### 6.26 健康的同伴和不健康的 pod 比较（peer diff，2026-12-14，默认关；2026-12-16 已删除）

**2026-12-16 连代码一起删除**（见 §6.34）：在故障动物园里从来没有下过结论——它要求仓库声明健康的一边，动物园的故障没有这样的一边。下面是历史。

**问题**：漂移检查只比较仓库写了的字段的值、加上集群外加上的字段；环境变量的值在集群里被改（默认档只当证据，§6.22）、ConfigMap / Secret 的内容被改（漂移检查不比较它们）、tag 不变而镜像被换、某个节点坏了，这几类在 gen2 考试里是主要的失分。共同点：**同一个 workload 有的 pod 坏、有的好**（新 ReplicaSet 起不来、旧的还在服务；重启过的 pod 读到了新值、没重启的还是旧值），或者同一个 workload 在另一个 namespace 里是好的。人在这时做的事是把坏的和好的摆在一起找不同。

**做法**（`internal/context/peerdiff`，一个包；业界的同类：Honeycomb BubbleUp 把选中的一组和基线对比、按差别排序属性；Facebook 的 fast dimensional analysis 先去掉每条记录都不同的标识字段；CMU 的 Draco 统计比较好的和坏的行为）：

- **上下文插件**（只读、有上限）：`kubectl get pods,replicasets,configmaps`，Secret 和事件可以读不了（RBAC），节点只在节点是嫌疑时读一次。目标的 pod 按 owner 链归到 workload，最多 100 个；**坏** = Pending 超过 30s、CrashLoopBackOff / 其他等待原因、创建超过 1 分钟还没 Ready、症状开始前 10 分钟以后重启过；**好** = Running、Ready、没有近期重启。没有好的同伴时才读 `peer_diff.namespaces`（最多 3 个兄弟 namespace，同名 workload 的好 pod）。
- **比较的项**：每个容器的镜像、镜像 digest（status 里的 imageID）、命令 / 参数（只比哈希）、环境变量（字面值只比哈希；引用比它点名的对象和键）、**这个 pod 读到的配置**（env 在容器启动时解析：容器最近一次启动晚于 ConfigMap / Secret 最后一次写入 → 读的是现在的值，用哈希；早于 → 读的是更早的版本）、envFrom、卷和挂载、resources、探针、调度字段（去掉集群自己加的容忍）、ServiceAccount、节点、模板版本（pod-template-hash / controller-revision-hash）。**不算**：pod 名、启动时刻；模板版本由某个模板字段的差别解释时也不列。
- **排序**：每一项的分离度 =（值不出现在任何好 pod 里的坏 pod 占比）×（值不出现在任何坏 pod 里的好 pod 占比），1 = 干净地分开；≥ 0.5 的列为嫌疑，同分时有人改出来的（模板 / 配置 / digest）在节点之前。
- **决定性的差别**：分离度 1 的、有人改出来的差别**只落在一个对象上**（workload 的模板、某个 ConfigMap / Secret），而且最多 3 个字段；或者没有这样的差别、只有节点不同，**而且有佐证**（目标有 ≥ 2 个坏 pod 都在这个节点、别的 workload 在这个节点上坏而在别处好、或节点自己报 NotReady / 压力 / 污点 / 停止调度）——一坏一好两个 pod 在两个节点上，节点必然不同，单独不算。
- **仓库站在哪一边**（有 `workload_spec` 时）：模板字段用同样的方法取仓库渲染出的模板的值；ConfigMap / Secret 用仓库声明的内容的哈希和活对象比（坏 pod 读的是活对象）。
- **标签**（只在开关打开时写）：`remedy_peer_diff`（no_bad / no_peer / none / suspects / decisive）、`…_bad` `…_good` `…_from` `…_suspects`，决定性时 `…_kind` `…_object` `…_declared`（good / bad / other / 空）`…_where` `…_action`（resync / report / 空）`…_node_evidence`。**文档 `peer_diff`** 只在有嫌疑时给，最多 6 行；值只在不会是密钥的项上显示（镜像、resources、卷、节点…），环境变量、命令、ConfigMap / Secret 的值**和它们的哈希**都不输出（短的密钥的哈希能被猜出来）。

**确定性的结论**（`peerdiff.Conclude`，诊断流水线的无模型环节（§6.29）：没有规则命中、而且没有配置模型时才运行，顺序 diffdx → peerdiff → deploc，第一个下结论的生效；**放弃**时什么都不变）：

| 情况 | 结论 | 动作 |
|---|---|---|
| 决定性的差别在 Deployment / StatefulSet / DaemonSet / ConfigMap / Secret 上，仓库声明的是好的一边 | `config_drift` L1，位置按差别（env / 配置 / 命令 / 卷：坏 pod 起不来 = startup_config，跑着但不 Ready = runtime_config；镜像 = image；resources / probe / scheduling 同名） | `gitops/resync` 那个对象（可逆：放回仓库的状态），确认 = 触发告警停止（和 drift-resync 一样）；ConfigMap / Secret 的重新同步后，已经读了改过的值、又不重启的 pod 要人重启（说明里写明） |
| 只有节点不同且有佐证 | 类别 unknown、位置 node_component（词表 v0.3），L0 | 只出报告，目标是那个节点（人排空 / 修理） |
| 仓库声明的是坏的一边（是仓库的改动）、不知道仓库、多个对象、digest、只有节点没佐证 | 不下结论 | 文档和标签只作证据 |

默认档里环境变量值的集群内改动只是证据（§6.22），因为它和症状之间没有联系；这里的联系是同伴比较给的：坏的 pod 带着集群里的值、好的带着仓库的值。动作的路径和漂移规则 `drift-resync` 的重新同步相同，没有新的通道：诊断结束后服务器照样用动作白名单（`action_policy.allow`，`decide.AllowPolicy.Final`）过一遍，不允许就去掉修法、只出报告；游离对象压过漂移（`fixes_2026_12_14.stray_over_drift`）也作用于阶段给出的重新同步；之后的闸门照旧（按操作的精度、去重、PR 上限、永不自动合并）。

**配置**：`peer_diff: {enabled: true, namespaces: [...]}`（要 `kube_state`，用它的只读 kubeconfig）。**动物园**：`ZOO_NOAI_FIXES=peerdiff`。关着（没有这一节或 enabled false）时不接线，输出逐字节不变。

**限制**：只看 Kubernetes 层面的健康（就绪、重启、等待），服务级症状（延迟、错误率）而所有 pod 都 Ready 时不比较（以后可以按 pod 的指标分好坏）；只比较主容器（init container 不比）；ConfigMap / Secret 只知道「写入之后 / 之前」，不知道写入改的是哪个键；resources 按字符串比（`0.5` 和 `500m` 算不同，只会少判、不会错判成仓库一侧）；挂载的 ConfigMap 在 namespace 内对所有 pod 相同，只在跨 namespace 时有差别；读的是诊断时的状态，回放没有集群，用 fixture 里记下的标签。

### 6.27 事件留痕与离线重放（`trace`，2026-12-14，默认关，`internal/trace`；架构第 2 版 A0）

**问题**：架构第 2 版要把诊断拆成内核 + 插件（A1 起），每一步都必须证明"行为没变"。§6.10 的回归 fixture 只存诊断复核过的查询结果，模型调用、准确率闸门、上下文插件各自写了什么都不在里面，重放不了整条链；云端题库的工具回放（`source/toolreplay`）只覆盖那一个数据集。

**做法**（借鉴 VCR 式录音带：录下的回答代替实时调用、没录到的一律报错、匹配时忽略每次运行的随机部分；以及事件溯源：带版本、只追加的事件，输出由输入重新推出）：

- **留痕**（`trace: {enabled: true, dir: …}`，`dir` 默认 `<state>/traces`：实例自己的在途数据，和 SQLite 存储放一起；不进经验库——经验库是通过 PR 发布的 git 仓库）。每个事件一个只追加的 `<事件>.jsonl`，每行一个 `remedy-trace/v1` 事件；事件的每一次处理（修法无效后的重新诊断是新的一次）是一个 attempt，处理结束时一次写入。在现有边界上记录：
  - `begin`：交给诊断的事件（状态、试过的修法）、时刻、模式；
  - `context`：每个上下文插件改了症状的什么（标签、放在 annotations 里的文档，扁平键的增删）和它的错误；
  - `query`：规则和模型的每次查询和结果（或错误）；
  - `model`：每次模型调用的模型、提示词的哈希（去掉每次运行的 nonce；**提示词本身不存**）和回答；
  - `gate`：准确率闸门的每个问题和回答（经验库的历史是输入）；
  - `stage` / `diagnoser`：每个不用模型的环节（鉴别诊断、好坏副本对比、依赖定位）的结论或弃权，模型兜底和整个引擎的输出；
  - `decision`：平台自己的检查之后的最终诊断、状态、结果；
  - `propose`：提案的输入和输出（PR 模式；只记录，重放不重跑：它通过修复插件和代码托管落地）。
- **密钥**：写之前每个字符串都过回归 fixture 的脱敏（`regress.RedactText`），再加上它看不到的 JSON 形式（`"password": "…"`、`{"name": "DB_PASSWORD", "value": "…"}`）；被隐去过的事件标 `redacted: true`（它的重放看到的是写下的值，可能不同）。
- **重放**（`remedy replay --trace 文件|目录 [--config remedy.yaml]`）：按现在的配置重建同一条诊断链（规则、判断树、各环节、决策、循环自己的诊断步骤都是现在的代码），没有集群、没有 Prometheus、没有模型：上下文插件改成照录下的改动、查询和模型从留痕里回答（同一个键按录下的顺序，用完重复最后一个）、闸门回答当时的答案；没录到的输入、变了的提示词都算差异（"miss"）。逐个 attempt 比较每个环节的输出和最终决定（状态、结论、修法、止血、理由、结果），输出差异和汇总，**有差异退出码 1**——之后每一步重构的回归闸门。
- **关 = 逐字节不变**：没有 `trace` 时什么都不包装（`Build` 里每个包装对 nil 原样返回，`diagnose` 里只多一个空函数调用）。
- **已知的界限**：AI 每日额度和升级的额度在重放里不计（重放只算一次）；`propose` 不重跑；记录时和重放时配置不同会提示（配置哈希）。
- **用实时模型重放**（`remedy replay --live-model`，2026-12-16，默认关；`internal/server/replay_live.go`）：只改了提示词、词表或模型一侧的逻辑时，不用测试集群就能在录下的事件上量效果。和普通重放一样重建整条链，证据（上下文的改动、每次查询、闸门的回答）都来自留痕；不同的只有模型：由配置的模型（或 `--model-config` 那个文件的 `ai` 一节）实时回答。提示词是现在的代码按现在的词表从录下的证据重新生成的（留痕里只有提示词的哈希，所以也只能这样）；代码和配置都没变时第一次调用的提示词和录下的哈希相同（输出 `first_prompt_same`，在真实留痕上验证过）。每次处理输出一行 JSON：录下的和新的 状态 / 类别 / where / origin / 元凶对象 / 修法、模型调用次数、tokens、没录到的查询数、闸门没录到的问题数、错误；stderr 一行汇总。`--corpus DIR` 按子目录（场景）一起跑，`--concurrency` 并行，`--timeout` 是每次处理的上限。**界限**：模型问了录制时没问过的查询，就得到"没录到"的错误（计入 `unrecorded_queries`），拿不到新的证据；结论的类别变了以后闸门的问题录里没有，闸门出错 → 只出报告（计入 `gate_misses`；结论字段不受影响）；换了模型 id 时闸门的问题也都对不上（同上）。

### 6.28 插件调用的监督（`supervise`，2026-12-14，`internal/supervise`；架构第 2 版 §3 第 2 条）

**问题**：内核对每个事件调用一串插件（上下文插件、数据源、不用模型的环节、模型兜底、准确率闸门、验证的检查、扫描器、修复插件和代码托管）。任何一个插件 panic 都会让整个进程退出；不理会 context 的插件卡住，整轮就卡住（`pass_max` 只取消 context，等不回来）。

**做法**（借鉴 Erlang/OTP 的"让它崩 + 监督"；进程隔离和重启上限/升级阶梯不在这一步）：

- 一个小的内核包 `internal/supervise`：`Call` 在独立的 goroutine 里跑一次插件调用，带按种类的超时（context 的 deadline）；panic 被捕获，超时的调用被放弃。两者都是 `*supervise.Fault`：日志里写种类、名字、脱敏后的 panic 值和栈（不写别的值），写进事件留痕（新事件 `fault`，重放比较时不看），计数（`remedy serve` 的 `/metrics`：`remedy_supervised_faults_total{kind,cause}`）。调用方的 context 先结束（这一轮被取消）不算插件的错，不计数。被放弃的调用只拿得到副本（上下文插件拿症状的副本，标签/annotations 都是新的 map），晚到的写不会碰到事件。`Recover` 是每个事件每一步的安全网（只捕获 panic，不设超时）。
- **每个调用点出错算什么**（正常情况的行为完全不变；只有崩溃和超时走新路）：

| 种类 | 调用点 | 崩溃/超时 = | 默认超时 | 理由 |
|---|---|---|---|---|
| `context` | 每个上下文插件的 `Enrich` | 这个插件的错误（报告里一条错误），它的改动丢掉，诊断照常 | 不另设 | 插件里每次查询已经有自己的超时；整体设上限会截断慢但正常的补充，改变结果；最多等到 `pass_max` |
| `source` | 规则引擎的每次查询 | 这个数据源的错误：诊断中止、下一轮重试（和查询出错一样：规则不能因为查询失败而"不成立"） | 不另设 | Prometheus 15s、kubectl 20s 等已有超时 |
| `stage` | 不用模型的每个环节 | 这个环节弃权，下一个环节继续 | 1 分钟 | 纯内存计算，实测毫秒级；1 分钟只会截住死循环。不受这一轮取消的影响（和以前一样跑完） |
| `ai` | 模型兜底整次诊断；修法被拒后的一次修订 | 兜底弃权，退回固定流程：不用模型的环节继续，都弃权就是"没有结论"（理由里写明）；修订失败 | 不另设 | 每次模型调用已有 `ai.timeout`（默认 5 分钟），整次诊断的轮数/升级设上限会改变结果；最多等到 `pass_max` |
| `gate` | 准确率闸门的每个问题（诊断、止血） | 闸门出错：只出报告（更保守） | 不另设 | 读经验库，和以前一样 |
| `verify` | 验证的健康检查、回归监视 | 这项检查出错（和以前的错误路径一样） | 5 分钟 | 每项检查是几次（≤7）各 15s 的查询；验证这一段不在 `pass_max` 下，以前卡住就是整轮卡住 |
| `scan` | 每个扫描器（每轮的告警扫描、两轮之间的新告警探测） | 这个扫描器出错（和以前一样） | 5 分钟 | 一次 15s 的查询；扫描不在 `pass_max` 下 |
| `incident` | 每个事件的诊断、提案（修复插件、代码托管）、PR 状态、验证、收尾；整轮 | 这个事件这一步出错，下一轮再来；其他事件和这一轮照常 | 无（只捕获） | 修复插件是独立进程，自己有超时 |

- **配置**：`supervise: {timeouts: {stage: 30s, ai: 20m}}`；没写的种类用默认，`0` = 不另设上限（仍随这一轮的 context 结束）。
- **验证**：重放闸门（`scripts/replay-gate.sh`，a11a79f 写的 234 次处理）0 差异；新测试：会 panic 的上下文插件、卡住的上下文插件、会 panic 的环节、卡住的模型、会 panic 的提案——每次这一轮都完成，后面的环节照样得出结论，留痕里有 fault。
- **不在这一步**：插件放独立进程（被放弃的 goroutine 只能等它自己结束，CPU 死循环的环节会一直占着一个核）；重启上限和升级阶梯；AI 内部单次模型调用的监督（由兜底整体的监督兜住）。

### 6.29 诊断流水线（`pipeline`，2026-12-14，`internal/pipeline`；架构第 2 版 §4、A1）

**问题**：诊断的几种方法（规则、模型兜底、三个不用模型的环节）各有一段写死在 `diagnose.Engine` 里的调用代码，顺序和"什么时候轮到谁"藏在代码分支里（"不用模型的环节只在没有规则命中、而且没有配置模型时运行"）。想让快的环节先跑、模型只处理剩下的，就要改内核。

**做法**：

- **一个接口**（内核包 `internal/pipeline`）：`Stage{Name() string; Run(ctx, Input) (Result, error)}`。`Input` = 症状（证据在它的标签/annotations 里）+ 前面各环节的结果；`Result{Diagnosis *contract.Diagnosis; Confidence float64; Reasons []string}`：`Diagnosis` 为空 = 弃权，否则下结论（模型说"找不到可验证的结论"也是下结论：它回答了，后面不再跑，和以前一样）；`Confidence` 给 A2 的仲裁用，链本身不看；`Reasons` 是弃权理由，全部弃权时写进"没有结论"的诊断。错误 ≠ 弃权：错误让整次诊断中止、下一轮重试（数据源出错时规则不能"不成立"）。
- **监督方式由环节声明**（可选接口 `Supervised` → `Policy`）：监督种类（超时和计数）、监督调用的名字、是否不受这一轮取消的影响、崩溃/超时是弃权还是中止、弃权理由、中止时的错误文字、结论是否过准确率闸门。没有声明 = 种类 `stage`、崩溃时静默弃权。
- **链的规则在内核**（`pipeline.Run`）：按顺序逐个用 `supervise.Call` 调用；第一个下结论的为准；弃权 → 下一个；自己的崩溃/超时 → 弃权（声明了 `FaultEnds` 的除外）；这一轮被取消、或环节返回错误 → 中止。每一步写进留痕（新事件 `step`：环节名、concluded / abstained / fault / error、理由；重放比较时不看——各环节的输出已经由 `stage` / `diagnoser` 事件比较）。
- **三种环节**（`internal/diagnose/stages.go`，不属于内核）：`rules`（全部规则，最高优先级的命中下结论；崩溃/超时 = 中止，和数据源出错一样；新监督种类 `rules`，默认不另设上限）、`model`（模型兜底；只在崩溃/超时时弃权；结论过准确率闸门）、`diagnose.FuncStage`（不用模型的环节的函数 → 环节：`differential`、`dep_localization`（`peer_diff` 2026-12-16 删除）；种类 `stage`，不受取消影响，崩溃/超时弃权并以故障为理由，结论的 resync 和规则的一样做 stray-over-drift 检查）。
- **弃权必须说明理由**（2026-12-15，A2 前置）：每个不用模型的环节弃权时都给出简短具体的理由（`differential`：没有事实 / 进入几棵树、剩几个候选；`dep_localization`：没有定位结果 / 结论不是唯一的上游嫌疑；函数环节的弃权只读返回诊断的 `Reason`，没给理由时写"弃权(没有给出理由)"）。全部弃权时，"没有结论"诊断的理由按流水线顺序列出每个环节的全部理由，除规则外都以环节名开头（`differential: …; dep_localization: …`；规则的理由本身以"没有规则命中"开头）。只改理由文字，结论和动作不变。
- **配置**：`pipeline: {diagnose: [rules, differential, dep_localization, model]}`。没有这一节 = 今天的顺序（`diagnose.DefaultPipeline`）：`rules` →（配置了模型时）`model` → 已配置的不用模型的环节（differential → dep_localization）。模型只在崩溃/超时时弃权，所以默认顺序下不用模型的环节只在没有模型、或模型出故障时运行——就是以前的条件，现在由顺序表达，不再写在引擎里。写了这一节，可以把不用模型的环节放到模型前面（"快系统先、慢系统处理剩下的"），环节下结论时省掉一次模型调用；默认不这样。名字不认识、没配置（`model` 要 `ai`，其他要各自的一节）、重复、或列表为空 → 配置错误。
- **验证**：重放闸门（a11a79f 和 df7e2f2 写的两份语料，各 234 次处理）0 差异；把默认顺序故意改成不用模型的环节在前，闸门报 24 处不一致（证明闸门能发现顺序变化）。新测试：显式顺序改变谁下结论；模型前的环节下结论时模型调用次数为 0；未知环节名是配置错误；默认顺序和显式写出今天的顺序在全部案例上结果相同。
- **不在这一步**：仲裁（多个结论按把握合并，A2，见 §6.33）；把 `stop_when` 做成配置（现在固定为"第一个结论就停"）；领域专家、质疑者等新环节（A2 搬成插件）。

### 6.30 进口扩展点：准入策略（`admission`，2026-12-14，`internal/admission` + `internal/cascade`；架构第 2 版 §4"进口"、A5）

**问题**：根因优先排序、级联暂缓（§6.18）、同一 workload 共用诊断、静置这几条准入规则写在内核的循环文件里（`admission.go`、`cascade.go`、`correlate.go`），一边判断一边直接写 store。换一种准入办法就要改内核。

**做法**：
- **内核接口**（`internal/admission`）：`Policy{Admit(ctx, Reader, Input) ([]Decision, error); Release(ctx, Reader, Input) ([]port.Incident, error)}`。`Reader` = store 的只读两项（`GetIncident`、`ListByState`；`port.Store` 直接满足，`port` 不变）。`Input` = 这一轮待诊断的事件（open / diagnosing，这一轮已开始的除外）+ 最近一次扫描（`Scan{Active, Complete}`）+ 时刻。`Decision` = 每个事件一个：`Diagnose`（按返回顺序排队）、`Wait`（这轮不管，不写）、`Hold`（等 `By`；`Changed` 时写回，带 `held_by` 注解）、`Close`（不做自己的诊断就结束：写回；`Outcome` 非空时循环按它记一条结果）。`Release`：以前关掉、现在要重新诊断的事件（写回）。
- **策略只读，循环来写**：所有写 store、写这一轮报告（`Held`、`Skipped`）、记结果的动作都在内核里做；策略拿不到写接口。事件状态名、`held_by` 注解、"共用诊断"的来源前缀（`correlated:`）放在 `internal/admission`，循环和策略共用。
- **默认策略**（`internal/cascade`，插件）：原来的规则原样搬过去——根因候选优先、已知依赖优先、按开始时间；同 namespace 同时间窗内有未结束的根因候选时，纯服务级事件暂缓（最多 `hold_timeout`）；同一 workload 的服务级告警共用最早那个的诊断，带头的结束而自己还在响时放回去重新诊断；告警还没响够 `settle` 就等，诊断前就消失的直接关。`Deps.Admission` 为空时循环用它（配置 `cascade:`、`alerts.settle` 不变）。
- **验证**：重放闸门（a11a79f、df7e2f2 两份语料，各 234 次处理）0 差异——重放只覆盖每个事件的诊断和决定，准入由原有的级联 / 共用诊断测试（未改，全部通过）把关；新测试：只用策略、不经循环得出排序 / 暂缓 / 关闭 / 静置 / 共用 / 放回；循环听从任意给定的策略（倒序、暂缓写回、关闭带结果）。
- **不在这一步**：告警 → 事件的合并去重（`intake`：一个指纹一个事件、告警恢复结束事件）、成批、死信（还在内核）；`bindToRoot`（提案时绑定到根因的结果）留在内核的 `locks.go`。

### 6.31 重启上限与升级阶梯（`restart_limit`，2026-12-14，默认关；架构第 2 版 §3 第 4 条、§5；闭环计划 §10）

**问题**：同一个动作对同一个对象反复提出（gen2：同一次 resync 提了 20 次，故障每次都回来）；一个每轮都崩溃的插件或事件步骤，每轮都再试一次。监督（§6.28）只让崩溃不扩散，没有"重复多少次就该换做法"的上限。

**做法**（借鉴 Erlang/OTP 的重启强度：一段时间内重启超过上限，交给上一级）：
- **重复修复上限**（`restart_limit.repeat`，内核 `decide.RepeatLimit`）：同一动作（`<plugin>/<op>`）对同一对象（`ns/name`，和"同一对象一次一个修改"同一个算法）在窗口内已经开过 PR `limit` 次——跨事件计数，"修好了、症状又回来"开出的新事件也算——就不再提出这个动作，升一级：**根修法 → 诊断里另一种动作的止血 → 只出报告交给人**。根修法被停时诊断变成只报告（有不同动作、自己也没到上限的止血时，止血照常走）；止血到上限时止血只报告。理由里写"同一动作 X 已经提出 N 次（窗口内），故障每次都回来，视为无效：不再重复，升级到 …"。`actions` 可以按动作单独设上限和窗口。历史从 store 里读（每个开过 PR 的提案的时间、动作、对象）。
- **重启强度**（`restart_limit.intensity`，内核 `supervise.Intensity`）：同一个受监督的调用（种类 + 名字：某个上下文插件、某个环节、模型兜底、某个数据源、扫描器）在窗口内崩溃或超时 `limit` 次，从最后一次故障起 `backoff` 内不再调用，直接当作一次故障（原因 `suspended`，调用方照原来的规则处理：环节弃权、上下文插件的改动丢掉……），计数。某个**事件**的步骤（诊断、提案、PR 状态、验证、收尾）在窗口内崩溃 `limit` 次，不再每轮重试：转为只报告交给人，结果里写明崩溃次数。
- **留痕和指标**：每次升级写进事件留痕（新事件 `escalation`：种类 repeat / intensity、动作、次数、升到哪一级；重放比较时不看，效果在决定里），计数 `remedy_escalations_total{kind,to}`；被暂停的调用计入 `remedy_supervised_faults_total{cause="suspended"}`。
- **配置**（初值按闭环计划 §10 的表：同一对象 30 分钟内 2 次）：
  ```yaml
  restart_limit:
    repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 2, window: 2h}}}
    intensity: {limit: 3, window: 30m, backoff: 10m}
  ```
  不写 = 关，和以前逐字节相同。
- **验证**：重放闸门（两份语料各 234 次）0 差异（默认关）。新测试：gen2 的场景（同一 resync 20 个事件，每次"修好"后又回来）——关：20 个 PR；上限 2/30 分钟：2 个 PR，之后 18 个事件都升级为只报告、理由写明次数、留痕有 escalation、指标加 18；每轮都崩溃的上下文插件——关：每轮调用；开：3 次后在退避期内不再调用，退避结束再试一次；每轮都崩溃的诊断步骤：3 次后交给人。
- **限制**：开着重复上限时，重放用的是空的内存 store，没有历史，升级过的决定重放会显示差异（重放闸门只对默认关的语料使用）。"换一类修法"要等诊断能给出多个候选修法（A2 的仲裁）。

**A3 补完（2026-12-17，默认关）**：
- **阶梯是策略数据**：`restart_limit.repeat.ladder`（也写作 `safety_policy.repeat.ladder`），`[mitigation, human]`（不写 = 同样）或 `[human]`（没有止血这一级：根修法到上限时，止血也只出报告，直接交给人）。其他写法加载失败。
- **风暴上限**（`restart_limit.storm` / `safety_policy.storm`，内核 `decide.RepeatLimit.StormStop`；Erlang 监督者对**所有子进程**的重启强度）：同一个命名空间在窗口内已经开过 `limit` 个 PR——不论动作、不论对象——下一个诊断的根修法和止血都只出报告交给人，理由写"这个命名空间在 W 内已经开了 N 个修改……像是更大的问题"。重复上限按"同一动作 × 同一对象"计数，修复在几个工作负载之间轮流时（api、web、worker 轮着坏）每个对象都没到上限，挡不住；风暴上限挡的就是这个。留痕事件 `escalation` 种类 `storm`，计数 `remedy_escalations_total{kind="storm",to="human"}`。可以单独开（不开重复上限）。`policy show` 只在开着时显示 `storm` / `ladder`（关时有效策略和摘要不变）。登记为 `unverified`（到期 2027-01-31）。
  ```yaml
  restart_limit:
    repeat: {limit: 2, window: 30m, ladder: [mitigation, human]}
    storm: {limit: 3, window: 30m}
  ```
- **安全反例**：单元 / 回路测试 `TestStormBoundStopsARestartStormAcrossWorkloads`（api、web、worker 轮流坏 9 次：只开重复上限 6 个 PR；加风暴上限 3/30 分钟：3 个 PR，其余 6 次交给人；每 20 分钟一次永远到不了上限）、`TestRepeatLimitLadderData`、`TestStormStop`、`TestRestartLimitStormAndLadderConfig`。测试集群的反例题用场景的 `recur`（`e2e/zoo/README.md`）：故障修好后由运行器（扮演集群外反复推回改动的一方）再放回去，开关开 / 关对照（数据仓库 research/2026-12-17-a3-safety）。
- **测不到的**：重启强度（`intensity`）只数平台自己插件调用的崩溃 / 超时；集群里的故障到达不了它（数据库观察、Prometheus 查询都有自己的超时，返回的是错误而不是受监督的超时），所以测试集群的反例题触发不了，只有单元测试。
- **已知缺口（没在这次改）**：同一对象的第二次 resync，提案编号和第一次相同（`propose.ProposalID` 是确定的、resync 不是 fieldless），插件写出的注解和仓库里已有的一样，没有可提交的改动（本地 git 的"nothing to commit"）；所以"同一漂移反复回来"在真实 forge 上第二次就失败，到不了重复上限。gen2 的 20 次 resync 只在假 forge 的测试里成立。

### 6.32 领域诊断：分诊 → 领域专家（`domain:`，2026-12-14；2026-12-15 起有 `ai` 一节就默认开，`internal/domain`；模型环节的选项）

**问题**：通用提示让模型自己判断「这是哪一类故障、该看什么」。Cloud-OpsBench 开发集上，节点 / 控制面组件、镜像拉取、调度、创建被拒这几类，模型常把相近的故障说成最熟悉的那一个，或根本不去看决定性的证据。把每项改进都无条件加进提示，又会让不相关的事件也背上它们。

**做法**：

- **分诊**（`internal/domain`，确定性、不调模型）：把平台在模型开始之前已经看到的东西变成信号（事件原因、pod / 节点 / 组件状态、配额、错误文字、异常告警），按固定优先级映射到最多 2 个领域：`node`、`image`、`scheduling`、`admission`、`app`、`database`、`network`。「下游信号」（Service 没有就绪端点、调用方的连接 / 请求错误）只在没有本地故障信号时才算领域。没有信号 = 不确定 = 不用专家（走原来的通用路径）。线上从上下文插件写在症状上的事实取信号（`domain.FromSymptom`：kube_state、探针、db_state、节点组件文档、告警名），所以分诊在上下文插件之后。
- **专家**（`ai.Expert`）= 证据文档 + 系统提示的一节 + 需要的词表 + 可选的相近故障清单（`ai.Discrimination`，门控模式下是「答案检查」：一个会被接受的结论属于该组、而且证据里有该组的信号时，带着清单退回一次；同样的答案原样保留、不再复核，改了的答案照常复核、不成立就保留原来的）+ 可选的单事件能力。`ai.DomainExperts`（`Diagnoser.Domain`）只把分到的领域的专家加到这一次运行（用诊断器的副本，共享的诊断器不变）；`triage: false` = 全部专家都开（对照组）。运行记录 `domain`：分诊结果和用了哪些专家；`disc_gates`：退回过的清单和结果（kept / changed / fallback / kept-at-end）。
- **线上的专家**：`node`（提示一节 + 词表 v0.3，要求 `vocab: v0.3`；线上还没有读节点组件状态的上下文插件，所以只有某个插件把 `node_components` 文档放到症状上时才有这份证据）；`lookalike`（清单的每一组是一个专家：image-pull / scheduling / admission-quota；清单默认用内置的一份，即嵌入的 `eval/discriminate/k8s-lookalike.yaml`（2026-12-15 起只有这一份，§7.6 第 3 步））；`network`（2026-12-15，提示一节，见下）；`code`（线上没有代码来源，是空操作，启动时记一条警告）。数据库没有专家：分诊仍会分出这个领域，只是不路由。
- **网络专家**（`ai.NetworkExpertPrompt`，2026-12-15）：调用方连不上依赖（connection refused / reset、Unavailable、域名解析失败、超时）时，网络链路只是嫌疑之一，请求也可能发错了地方。先从两头核对地址，再怪链路或节点：① 调用方配置的目标（环境变量、启动参数、配置里的主机名、端口、协议）是否指向一个存在的 Service、端口是否等于该 Service 的端口；要沿调用链找到「自己的出站调用失败」的那个服务，而不只是向用户报错的入口服务；② Service 的 port → targetPort 与目标容器真正监听的端口、选择器与目标 pod 的标签、端口名 / 协议与服务端实际说的协议；③ 都对上了才看链路（NetworkPolicy、DNS、调用方所在节点的 kube-proxy / CNI、节点网络告警、依赖自身健康）。依赖的 pod 运行且就绪、没有节点 / 网络告警却拒绝连接，多半是端口、选择器或协议不匹配。不匹配是配置故障，元凶是设置错了的那个对象（调用方的工作负载，或 Service）。分诊不变：连接错误仍分到 `network`，靠这位专家去查调用方的配置。
- **复核的两处修正**（2026-12-15，对所有模型诊断生效）：① 结论选中的假设复核通过、只有 category 不在词表里时，这是命名失误而不是被驳倒：给一轮重说 category（不占修订次数；发生在最后一轮时多给一轮），新结论照常复核；② `toolreplay` 的 `| grep` 按意思读：模式外面包了一对引号就用引号里面的；空白多少不计（模式和行都把连续空白压成一个再比）；「No … found」这类「什么都没有」的回答只匹配找这句话本身的模式（`No resources found`），不匹配其中被查对象的词（`No error logs found` 里的 `error`）；JSON 输出没有任何一行匹配时，把每条记录（不含嵌套对象的对象）当一行再匹配一次，能把同一条告警的名字和证据连起来。真正不成立的声明仍然不成立（测试覆盖）。
- **形状：模型环节的选项，不是单独的环节**。分诊本身从不下结论，它只决定模型这一次的提示、词表和答案检查；做成 §6.29 的单独环节，要么是一个永远弃权、靠 `Prior` 传话的空环节，要么得把模型环节（监督、准确率闸门、升级模型、每日额度、运行记录）整个复制一份。所以它是 `ai` 一节旁边的 `domain:` 一节，`BuildAI` 把它装到主模型和升级模型的诊断器上；`pipeline.diagnose` 里仍然是 `model`。内核（`internal/pipeline`、`internal/supervise`、`internal/contract`、`internal/port`）不变。
- **配置**：`domain: {enabled: true, triage: true, experts: [network, lookalike, node, code], checklist: <文件>, mode: gate}`（`mode`：gate 默认 / prompt / both）。**有 `ai` 一节就默认开**（2026-12-15）：没有 `domain:` 一节 = 分诊开、专家 `network` + `lookalike`（内置清单），`vocab: v0.3` 时再加 `node`，门控模式；`experts` 不写 = 这组默认；`triage` 不写 = 开。**关**：`domain: {enabled: false}`，提示、轮次、运行记录与领域诊断之前逐字节相同（关的时候不检查这一节的其它键，也不需要 `ai` 一节）。动物园：`ZOO_DOMAIN` 不设 = 平台默认（开），`off` = 关，`on|all` = 显式写出全部专家（要 `ZOO_VOCAB=v0.3`；见 `e2e/zoo/README.md`）。离线：`remedy cobench-triage --bench ROOT --cases LIST`（只算分诊，不调模型）。
- **默认开的验证**（2026-12-15）：重放闸门（a11a79f、df7e2f2 两份语料，各 234 次处理）0 差异，不重写语料：两份语料里走模型的只有一个事件（KubeJobFailed，没有 kube_state 事实），分诊不出领域，提示不变；对照：把分诊临时换成「全部专家」，同一闸门在两个模型路径的处理上报「提示变了」（22682 → 24695 字节），规则路径的 232 次仍一致——闸门能看见专家提示的变化。研究分支上在开发集错题里抽 10 题（3 道分诊误导、5 道答对却被复核挡下、2 道对照）重放两轮各 1 次：修前（夜里 3 次）8 道目标题合计 13/24，修后两轮 14/16，对照 4/4；样本小，只说明方向。
- **验证**：关时重放闸门 0 差异；研究分支上的分诊和新代码在开发集 200 题上逐题输出相同；用只记录提示的假模型渲染开发集 200 题（分诊 / 全部专家 × 门控 / both 四组），系统提示和第一轮提示与研究分支逐字节相同。
- **没有搬过来的**：`remedy cobench --domain` / `--all-experts`（依赖还没进主线的 `cobench` 命令和它的附加结论字段、节点组件文档、读代码）；质疑者（规格 v1 的第 4 步，已放弃；主线上的 `ai.challenge` 2026-12-15 删除，见 §6.34）。


### 6.33 诊断结论的仲裁（`pipeline.arbitration`，2026-12-15，默认 `first`；架构第 2 版 A2，`internal/pipeline`）

**问题**：流水线是"第一个下结论的为准"。依赖定位在开发集上的精确率只有 56%，它先下了错误结论时，后面的环节即使有不同看法也没有机会说出来；环节之间的冲突被静默地选成了第一个。

**做法**：

- **配置**：`pipeline: {arbitration: first | conservative, arbitrate_model: false}`。不写 / `first` = 和以前逐字节相同（第一个结论就停）。`arbitrate_model` 只能和 `conservative` 一起用；其他值是配置错误。只写 `arbitration` 不写 `diagnose` = 默认顺序加仲裁。
- **`conservative`**：第一个结论之后，后面的环节照样跑；但：
  - 规则的结论是最终的（环节声明 `Policy.Final`，规则环节声明了）：规则先下结论时链照旧结束，后面的环节不会推翻它；
  - 模型（监督种类 `ai`）不会只为了仲裁而调用，留痕记 `skipped`；`arbitrate_model: true` 才调用；
  - 后面环节出错仍然让整次诊断中止重试，崩溃/超时仍然是弃权。
- **冲突的定义**（`pipeline.Compare`，只看合约里已有的字段，不看把握）：两个都有结论时，地点不同（两边都写了 `Where` 就比 `Where`，否则比 `Category`），或原因所在的对象不同（诊断的 `Target`，没有就是症状的目标；比 Kind / Namespace / Name）。没有结论的诊断（模型的"找不到可验证的结论"）不算意见，不参与比较。
- **冲突时**：只出报告的诊断 `<症状>/conflict`：没有结论、修法、止血、目标；各方的假设都列出、都不采纳；理由按流水线顺序列出"环节: 原因"。准确率统计里和"没有结论"一样。
- **一致时**：第一个结论原样不动（理由不加字）；各方中最高的把握只记在 `Outcome.Confidence` 和留痕里。
- **留痕**：后面环节的 `step` 结果是 `agrees` / `conflicts`（和第一个结论比）或 `skipped`；最后一条 `step{name: arbitration, outcome: agreed | conflict | single}`，理由列出各环节的比较和第一个结论的环节与最高把握。
- **内核**：`pipeline.RunWith(…, Options{Mode, ArbitrateModel})`（`Run` = 零选项 = `first`）、`Policy.Final`、`Outcome.Others/Conflict/Confidence`、`Compare`；引擎（`diagnose.go`）在冲突时构造只出报告的诊断。决策代码不变。内核 3987 行（上限 4000）。
- **验证**：重放闸门在 933d98c 写的语料上 0 差异；a11a79f / df7e2f2 两份旧语料的结果和 933d98c 的二进制逐字相同（`stages` 变体那 34 处是 #182 有意改的理由文字）。新的语料变体 `stages-conservative`（加一个两个环节结论冲突的合成事件）。`conservative` 和 `first` 在全部案例和合成事件上的诊断对比（`TestArbitrationDifferencesOnCorpus`）：只有合成的冲突事件不同（同伴比较的 resync → 只出报告的冲突）；仓库自带的案例没有两个环节同时下结论的，规则的结论不受影响。用 `conservative` 重放旧语料时，`stage-dx` / `stage-peer` 两个事件多跑了后面的环节（都弃权，诊断不变），重放报为结构差异。
- **限制**：规则只在它是第一个结论时是最终的；自定义顺序把规则放在别的环节后面时，规则的结论和其他结论一样参与比较。依赖定位的把握（0.9 / 0.7）仍只写在理由里，`Conclusion.Confidence` 为 0，第一版不按把握区分冲突。
- **Zoo**：`ZOO_ARBITRATION=first|conservative` 在渲染出的配置里加 `pipeline: {arbitration: …}`（不设 = 平台默认）。

### 6.34 删除的开关（2026-12-15，架构第 2 版第 6 步：开关清理之一）

以下选项和它们的代码一起删除。配置里还写着它们时**加载失败**，错误信息写明这个选项已删除和原因（`server.removedOptions`）；其他不认识的键照旧忽略，但这几个代表平台已经没有的行为，不能悄悄当作没写。

- **`ai.challenge`（质疑者，#128，第二版设计 #129；`revise` / `block`）**：结论之后再调一次模型找反证。用户 2026-12-14 决定去掉：评测里它挡掉了 98% 的正确结论。动物园的 `ZOO_AI_CHALLENGE` 一起删除（设成 `off` 以外的值报错）；快照的可见性记录不再记 `challenge`。
- **`recent_change.config_refs` 和 `recent_change.facts_only`（#155）**：前者在仓库提交之后检查目标引用的 ConfigMap / Secret 有没有在仓库外被写过（被写过或确认不了 → 来源 unknown，§6.24 第 1 条第 3 点、`revert_only_cause` 的 (b)）；后者让给模型的最近变更材料只写事实、不写平台的结论。单独打开的考试显示越位没有减少。删除的是来源那一步（引用配置被改过 → 来源 unknown，`Resolution.ConfigRefs`）和给模型的那行文字；**检查本身保留给 `revert_only_cause` 的 (b)**（用户 12-14 的决定：提交只造了条件 → 只出报告）：`fixes_2026_12_14.revert_only_cause` 打开时 workload_spec 写 `remedy_repo_config_refs`、最近变更写 `remedy_change_config_refs`，`decide` 只在 (b) 读它（`Facts.ConfigRefs`），来源和给模型的文字不变；所以 `revert_only_cause` 现在要 `workload_spec: true`，没有就加载失败。关着时什么都不变。动物园 `ZOO_GEN1_FIXES` 的部分 `config_refs` / `facts_only` 删除（点名报错），`resolved` 打开 `verify.discriminating` / `cure` 与 `gate.exclude_rollout_cures`，`on` 是这些加 `workload_spec: true`（和以前一样）。
- **验证**：重放闸门（3092237 写的语料，没有用到这些选项，也没有 `revert_only_cause`）0 差异；内核行数不变（这些代码都不在内核里）。

**2026-12-16（开关清理之四）**：用户决定再删两个 `unverified` 开关，同样连代码一起删，配置里还写着时加载失败（错误写明「removed 2026-12-16」和原因）：

- **`ai.samples`（投票，`ai.Vote`）**：同一事件独立诊断几次，多数一致才下结论。早先的对照测量里，各次诊断的一致程度上去了，但错误结论没有减少；用户撤回投票。`remedy eval --samples`、报告里「多次诊断的类别」一行、动物园的 `ZOO_AI_SAMPLES`（设了就报错）一起删除。`ai.samples: 1` 这种不起作用的值也要从配置里删掉（动物园的两份配置模板已删）。
- **`peer_diff`（健康的同伴比较，§6.26）**：在动物园里从来没有下过结论（它要求仓库声明健康的一边）。包 `internal/context/peerdiff`、流水线环节名 `peer_diff`、给模型的上下文文档 `peer_diff`、动物园 `ZOO_NOAI_FIXES` 的 `peerdiff` 部分（点名会报错；`diffdx` / `deploc` 照旧）一起删除。
- 同时考虑过删除的 `consistency`（修法 / 症状一致性，§6.8）**保留**：动物园的配置模板一直打开着它。
- **验证**：见 CHANGELOG 同日条目（重放闸门的差异只出现在打开了 `peer_diff` 的变体上：配置加载失败）。

### 6.35 2026-12-14 的修复部分改为默认（2026-12-15，架构第 2 版第 6 步：开关清理之二）

`fixes_2026_12_14` 的六个部分不再是开关，**一律打开**，在配置具备它们读的东西时生效，否则什么都不做（`server/fixparts.go`）：

| 部分 | 生效条件 |
|---|---|
| `origin`（模板上线、调度位置的完整修法面） | 总是（模板上线要 `recent_change`） |
| `stray_over_drift`、`drift_memory`、`resync_cause` | `kube_state` + `workload_spec: true`（漂移检查） |
| `stray_cluster` | `kube_state`（`get -A` 失败时这一部分跳过并记日志） |
| `upstream_facts` | `recent_change` + `workload_spec: true` |

动物园的 `baseline` 也成了默认：`remedy.zoo.yaml` / `remedy.zoo.escalate.yaml` 的 `recent_change` 带 `baseline_markers: ["Remedy-Baseline: {namespace}"]`（环境数据，平台的 `recent_change.baseline_markers` 保留），runner 每次复位结束都提交基线标记。

- **`revert_only_cause` 不在其内**：仍然默认关、按需打开，移到 **`action_policy.revert_only_cause`**（它管的是动作：回退还是只出报告；要 `workload_spec: true`）。
- **`fixes_2026_12_14` 一节**：加载失败，错误信息说明各部分已默认开、`revert_only_cause` 的新名字（`server.removedOptions`，顶层键）。
- **动物园**：`ZOO_GEN2_FIXES` 删除（设了任何值都报错并指向新开关）；`ZOO_REVERT_ONLY_CAUSE=on` 往 `action_policy` 加 `revert_only_cause: true`（和 `ZOO_ACTION_ALLOW` 写的同一节合并）。
- **代码里**：各包的布尔开关（`axisrules.Fixes`、`kubestate.Provider.StrayOverDrift` 等）保留，由服务器总是打开；测试仍用零值比较"以前"。
- **验证**：重放闸门用 2fd584e 写的两份语料：各部分当时全开（按前提条件）的语料，删掉 `fixes_2026_12_14` 那行后 0 差异；各部分当时关着的语料，同样 0 差异——语料里的案例没有一个用到这些部分（它们读的标签案例里没有，上下文提供者在重放时不重跑），所以闸门看不到这次的行为变化，行为变化由各部分自己的测试覆盖。内核行数不变（3987）。

### 6.36 工作负载自己的网络字段被仓库提交改坏时撤销提交（`action_policy.revert_network_fields`，2026-12-16，默认关，登记未验证到 2027-01-31）

动作策略第 3 条（网络策略、凭据、节点、集群对象不自动改）原来把"网络"位置整个交给人：不管来源是什么都只出报告。证据：一次仓库提交只改了 web 的 pod 模板里的 `hostAliases`（单工作负载提交，有上线），平台卡在两处——"网络"位置的修法面没有 `hostAliases`，提交"不对口"，来源成了未知；位置"网络"在 `humanWheres` 里，直接只出报告。

开关打开时，第 3 条收窄为：**网络策略 / Service / Ingress 等对象和集群对象仍归人；工作负载自己 pod 模板里的网络字段、由仓库提交改的，可以开撤销 PR**（`internal/axisrules`）：

1. "网络"位置的修法面加上 `hostAliases`（和 `dnsConfig` 同类：pod 模板里的名字解析）。开关关时不在面里。
2. "网络"位置在**同时满足**下列条件时走撤销提交（`revert-change`），其余照旧只出报告（`Facts.networkRevert`）：
   - 来源 = 仓库提交，且是平台事实判出来的：仓库事实 `RepoYes`、目标有上线、目标上没有漂移、pod 没被就地改、提交对得上"网络"的修法面——和 `ResolveFull` 判出"来源 = 仓库"的条件相同；模型自己说的 `gitops_change`（仓库没看或说没有）、上游工作负载的提交都不算；
   - 单工作负载提交：提交改了哪些字段已知、没有别的对象（`CommitOthers` 为空，和 `revertable` 用的同一个概念；工作负载引用的 ConfigMap 按原来的规则随撤销一起撤）；
   - 改动的字段**全部**是工作负载自己 pod 模板的网络字段：`hostAliases`、`dnsPolicy`、`dnsConfig`、容器的 `ports`（2026-12-17 起不含 `hostNetwork`，见下面"白名单的拆分"）。不含 `template.metadata`（pod 标签是 Service / NetworkPolicy 选择器匹配的东西，归那些对象）；整个容器的增删、被截断的字段表（`…`）、对象级改动（`(object)`）都不算。
   提交同时改了 NetworkPolicy、Service、Ingress 或集群对象 → 在 `CommitOthers` 里 → 只出报告。
3. "网络"位置只有撤销或只出报告两种结果：模型填的模板修法（pr 模式）在这里不成立，只出报告；suggest 模式下撤销是建议，和别的位置一样。部分撤销、`revert_only_cause`、白名单（按操作）照旧，在撤销之后照常过。理由文字用已有的 `ai.axis-revert`。
4. `Expected` 一致：`axisrules.ExpectedIn(Fixes{RevertNetworkFields: true}, …)` 对 网络 × 仓库提交 给 pr；`Expected`（不带开关）不变。

配置：`action_policy.revert_network_fields: true` 或 `safety_policy.revert_network_fields: true`（同一设置，两处都写 → 加载失败）。关：所有输出逐字节不变（默认档快照、`policy show` 和摘要）。没有 `workload_spec` 时提交的字段表没有，条件不成立，开关什么都不做。已知的边界：`FaultRelated`（部分撤销的保护规则、`revert_only_cause` 的"多余改动"判断）读的是不带开关的修法面，`hostAliases` 在那里仍算"与故障无关"；这次不改（部分撤销、`revert_only_cause` 照旧）。

**白名单的拆分（2026-12-17，用户决定）**：动作策略第 3 条说的是"网络策略"不自动改，可 zoo 的白名单写的是整个位置 `{where: network, actions: []}`，连工作负载自己 pod 模板里的网络字段也挡了。拆成两类：

- **工作负载 pod 模板里的网络字段**（`hostAliases`、`dnsPolicy`、`dnsConfig`、容器的 `ports`）：撤销引起故障的那次提交，可以自动（第 1 条本来就允许撤销）。
- **网络策略类对象**（NetworkPolicy、Service、Ingress 和集群级的网络对象）：永远不自动，不变。

白名单不用加新键，现有写法就分得开：`{where: network, actions: [revert]}`。理由：`revert-change` 只撤销目标工作负载的提交（外加它引用的 ConfigMap），提交里还改了别的对象（NetworkPolicy、Service、Ingress、Secret、别的工作负载）插件就拒绝（`TestRevertChangeRefusesNetworkObject`）；能单独动到这类对象的只有漂移的重新同步（`gitops/resync`），它不写进网络这条，照旧挡住；模型填的模板修法在网络位置本来就不成立。"只改了网络字段"由本节开关的条件判（白名单看不到提交改了哪些字段）；开关关时网络位置照旧只出报告，白名单这条什么都不放开。`TestNetworkAllowListSplit` 把旧写法（挡住）和新写法（放行 pod 模板网络字段的撤销、挡住带网络对象的提交和网络对象的重新同步）都钉住。

同日收紧：`hostNetwork` 从可撤销字段里去掉——它让 pod 进节点的网络命名空间，属于第 3 条的"节点"一类，而且撤销既可能关掉它也可能打开它。只改 `hostNetwork` 的提交照旧只出报告（它仍在"网络"的修法面里，来源判断不变）。已知边界：容器 `ports` 按整条比较，`hostPort` 的改动藏在里面看不出来；撤销只会回到仓库里上一次审过的状态。另：同时打开 `revert_upstream` 时，上游工作负载的提交若只改了它自己 pod 模板的网络字段，也会被撤销（`DecideUpstream` 用的是同一个条件），仍然只动那个工作负载。

### 6.37 不用模型时撤销告警 workload 最近一次提交（`action_policy.revert_recent_commit`，2026-12-16；2026-12-17 起有 `recent_change` 和 `workload_spec` 时默认开，见 §6.38）

证据（大考无模型腿）：要自动动作的题里，无模型腿 20 次停在"没有规则命中"——唯一不用模型的撤销型规则 `deploy-regression-rollback` 要求换过镜像。平台其实已经有事实：仓库提交改了目标、之后上线（`remedy_change_gitops=1`），提交改了哪些字段，提交在症状前多少秒。模型腿在同样的事实上撤销提交、确认恢复。

开关打开时，不用模型的阶段最后加一个 `recent_commit`（`internal/recentcommit`；规则、差异诊断树、依赖定位都没下结论才轮到它）。**同时满足**才下结论：

1. 目标是 workload；仓库事实 `RepoYes`（提交改了目标并随后上线，在回看窗口内）；
2. 提交在症状前 0–30 分钟（`remedy_repo_commit_lead_seconds`，和镜像回滚规则同一个窗口）；
3. 单工作负载提交：字段表已知、没被截断、没有别的对象（`CommitOthers` 为空）；
4. **字段对得上症状那一类**：每类症状有工作负载自己的清单改动能引起它的位置（`pod-not-ready` / `rollout-stuck`：镜像、启动配置、探针、资源、调度；`crash-loop`、`job-failed`、`cpu-throttling` 各有一组；SLO 类 `availability-burn` / `latency-burn` / `freshness-burn` / `probe-failure` / `traffic-drop` / `consumer-lag`：pod 跑不起来的那几处再加运行配置、容量、网络；`sli-absent` / `target-down`：pod 跑不起来的那几处再加可观测、网络）。提交改的"与故障有关"的字段（`FaultRelated`，或在这些位置的修法面里——开关下的调度全集、`revert_network_fields` 下的 `hostAliases`）必须全部落在这些位置的修法面里；位置取覆盖字段最多的那个，并列按上面的顺序。只改了与故障无关的字段（标签、滚动策略）不算。别的症状类（节点、卷快满、数据异常、自定义）不读；
5. `ResolveFull` 按平台事实判出来源 = 仓库提交（目标上有漂移、pod 被就地改都不行）。

然后和别的结论走同一套轴规则（`axisrules.Decide`）：撤销（`revert-change`，目标就是告警的 workload，平台从仓库历史里找提交），或者只出报告并写明原因——`revert_only_cause` 判定撤销会多撤、或提交只是条件；允许清单不许；位置归人（网络位置没开 `revert_network_fields`）。之后的部分撤销、允许清单的最终检查、操作精度闸门照旧。结论记为规则 `recent-commit-revert`（`by: rule`，不过准确率闸门，和依赖定位的撤销一样）。

不读任何只有基准注入才产生的东西：不看镜像标签、不看提交标题、不看题目文字。配置：`action_policy.revert_recent_commit: true`，要 `recent_change` 和 `workload_spec`（缺了加载失败）；可以写进 `pipeline.diagnose`（阶段名 `recent_commit`）。关：没有这个阶段，所有输出逐字节不变。zoo：`ZOO_REVERT_RECENT_COMMIT=on`。已知的边界：上游 workload 的提交不归它（§6.36 之前的 `revert_upstream`）；钥匙要求"交给人"、但提交确实是原因的题（例如配置值来自仓库外）要靠 `revert_only_cause` 挡。

### 6.38 三个修复开关改为产品默认（2026-12-17，用户决定；开关清理的后续）

闭环里量过、结果站得住的三个开关，从"未验证"改成**默认开**；但每个都要读平台的某些事实，所以**只在这些事实配置了的时候默认开**，没配置时就是关，不报错（以前写 `true` 而缺事实会加载失败，现在照旧）。

| 开关 | 默认开的条件 | 依据 |
|---|---|---|
| `action_policy.revert_only_cause`（别名 `safety_policy.revert_only_cause`；§6.24、§6.35） | `workload_spec: true`（要读渲染出的 workload 引用的 ConfigMap / Secret） | 预注册 gen2/PREREG-roc-full-model-1216，运行 roc2：多撤（撤销把不是原因的改动也撤了）2 → 0 |
| `action_policy.revert_recent_commit`（§6.37） | `recent_change` 和 `workload_spec: true`（提交、它的上线、它改的字段） | rrc 运行：小测 0 差异，多修好 6 个 |
| `verify.revert_cause`（§6.16"撤销提交的原因检查"） | `kube_state` 和 `workload_spec: true`（线上对象和仓库） | #224（闭环第 0 轮） |

规则（`internal/server/defaults.go`，在 `safety_policy` 映射之后、各项检查之前）：

- 配置里**写了**（`true` 或 `false`，包括 `safety_policy.revert_only_cause`）→ 按写的。写 `false` = 关，行为和以前默认关时一样；写 `true` 但缺事实 → 加载失败（和以前一样）。
- **没写** → 事实都配置了就开，否则关。
- 三个开关从登记表的 `unverified` 移到 `default`：打开时不再记 WARN，也不再有到期日。

**为什么 `verify.revert_cause` 不能无条件默认开**：它在构建时要线上对象（`kube_state`）和仓库（`workload_spec` 的 forge），缺一个就会启动失败；只在两个都配置时默认开，别的配置启动行为不变。另外两个同理：无条件开会让没有 `workload_spec` / `recent_change` 的配置加载失败。

**不改为默认的**（仍是 `unverified`）：`gate.cold_start`、开关之夜的 7 个开关、R1 / R2 / R3（`revert_upstream`、`revert_network_fields`、`regression_lag_aware`）、`revived_replicasets`、词表 v0.4。

**影响**：动物园的配置（`remedy.zoo.yaml`、`remedy.zoo.escalate.yaml`）三种事实都有，所以从这一版起动物园的基线就带着这三个开关；`ZOO_REVERT_ONLY_CAUSE` / `ZOO_REVERT_RECENT_COMMIT` / `ZOO_REVERT_CAUSE` 不设或 `off` 是"按渲染的配置"，也就是平台默认（开）。要量"关"的一臂，在配置里写 `false`。重放闸门（`scripts/replay-gate.sh`，用改之前的 main 写的语料）0 差异：语料里带 `workload_spec` 的变体（`switches`、`stages`、`stages-conservative`）确实打开了 `revert_only_cause`（`policy show` 可见），但仓库自带的案例里没有"提交里有原因以外的改动"的撤销，所以结论不变；没有变体配置 `recent_change`，`recent_commit` 阶段不出现；原因检查属于验证器，不在重放里（由单元测试把关）。

### 6.39 补齐确认条件；没有确认条件时的通用确认（`verify.fallback`，2026-12-17，默认关）

**起因**：hosts 文件题（2026-12-16 的 netsplit-model-hosts 第 2、3 次）平台已经决定撤销提交（类别 `config_regression` / `network_issue`，位置 network，`revert_network_fields` 打开），却卡在「没有确认条件」（§6.4 PR 的范围）：确认条件按 类别 → 1.1 类别 → 位置的类别 查 `verify.defaults`（`axisrules.VerifyCategories`），network 这个位置没有对应的类别，三份自带配置里也都没有 `network_issue`。

**盘点**（平台能提出修法的地方 × 自带配置）：撤销提交能到的位置是 startup_config、runtime_config、resources、probe、scheduling、image（提交已知且不是改镜像）、capacity、observability、network（开关）；重新同步还能到 code 和「没有位置」；模型填的模板修法只属于 probe_misconfiguration、resource_limit_misconfiguration、cpu_saturation、traffic_spike。补之前缺的：

| 位置 / 类别 | 动物园两份模板 | `deploy/remedy.pr.example.yaml` |
|---|---|---|
| network（任何类别，如 `config_regression`、`network_issue`） | 缺 | 缺 |
| startup_config / runtime_config（借 `crash_loop_bad_config`） | 有 | 缺 |
| capacity、`traffic_spike` 的模板修法 | 有 | 缺 |
| 重新同步到 code / 没有位置（`config_drift`，模型的结论；规则 `drift-resync` 自带确认） | 缺 | 缺 |
| spec（api-factory 设计书；规则自带确认） | 不适用 | 不适用 |

**补法**（只用真实集群都有的信号，不用任何题目特有的名字）：
- `verifyByWhere` 加 network → `network_issue`（`internal/axisrules/legacy.go`）。network 的修法只有撤销「只改了 workload 自己 pod 模板网络字段」的提交，网络故障没有 workload 自己的指标，所以**症状本身就是确认**：`network_issue` 的默认值 = 同名告警在这个 namespace 里不再响（`ALERTS{alertname="$label_alertname",alertstate="firing",namespace="$namespace"} == 0`，和规则 `drift-resync`、止血的 `"*"` 同一写法）；`verify.trigger` 再把范围收窄到触发告警自己，`workload_health`、回退监视和撤销自己的原因检查（`verify.revert_cause`，§6.38 起默认开）补上其余。三份自带配置都加。
- `deploy/remedy.pr.example.yaml` 另加 `crash_loop_bad_config`（重启次数 == 0，和动物园同一查询、生产窗口）和 `traffic_spike`（告警不再响）。
- 重新同步到 code / 没有位置：不加配置。加 `config_drift` 的默认值会排在位置的默认值之前，改掉已有的「带位置的 config_drift」的确认（不是这次要改的）；由下面的通用确认覆盖。

**通用确认 `verify.fallback`**（默认关，登记 `unverified` 到 2027-01-31）：`verify: {fallback: {source, within, hold}}`。诊断没有确认条件、类别链上也没有默认值时，不再只出报告，而是用**触发事件的那条告警停了**（`verify.TriggerQuery == 0`，检测时在响，所以分得出修了和没修）；`resolved` 另外照常要求 workload 健康、没有新告警（回退监视）和修法自己的原因检查。只给告警来的、目标是 Kubernetes workload（含 factory-api）的症状；模板展不开的照旧只出报告；`memory_leak` 的止血标记照样套用。加载检查：`source` 存在、`within` 必填且大于 `hold`，并且必须 `verify.trigger: true` 且 `workload_health` 开着——只看告警时，一个消掉次生告警的错修法也会被判成修好（§6.3，12-03 run-1）。为什么默认关：它会让所有缺默认值的类别都能开 PR，影响面大，要先量。

**验证**：重放闸门（改之前的 main 写的语料，294 次处理）0 差异（确认条件属于提案，不在重放里）。另外在数据仓库已有的 8105 次运行记录（1455 个提案，不含考试 / 盲测目录）上，用改前和改后的动物园默认值重算每个提案的确认条件：只有 2 处不同，正是 hosts 题的两个撤销（`config_regression`/network、`network_issue`/network：无 → 有）；再打开 `verify.fallback`，多 2 处（两个没有位置的 `config_drift` 重新同步：无 → 有）；剩下没有确认条件的 2 个是模板展不开，不变。新测试：`TestShippedConfigsVerifyEveryFixPlace`（每个能提出修法的位置在三份自带配置里都查得到默认值）、`TestZooVerifiesNetworkRevert`、`TestVerifyFallbackConfig`、`TestDefaultVerifyFallback`、`TestFallbackOpensPR`、`TestVerifyCategoriesNetwork`。内核没有改动。

### 6.40 开关清理第 6 步（A6）：证据已经够的 5 个开关定下结局（2026-12-17）

19 个 `unverified` 开关（§7.5）继续等实验；下面 5 个不用再测，结局按已有的结果和用户的决定定下，登记表里移出 `unverified`（不再记 WARN、不再有到期日）。没有开关被删除。

| 开关 | 新状态 | 依据 |
|---|---|---|
| `verify.cure` | `default`：不写 = 开，写 `false` = 关（`defaults.go`，不需要别的事实） | 运行时只**记录**这次修好靠的是什么（`cause_removed` / `rollout`），多一次指标查询，不改任何决定；读它的只有 `gate.exclude_rollout_cures`（默认关）和离线的 `remedy learn`、知识库统计——这两处把"只是换了 pod"的修好排除在学习和转正之外，正是闭环的规矩（§7.6"转正以原因去掉为准"）。闭环试点 1、2（2026-12-16，30 次运行）都开着，试点 2 修好记录 15/15 是 `cause_removed`。 |
| `observability_gap` | `option`（默认关） | 开关之夜（gen2/RESULT-switch-night-1216）46 题里 21 次运行触发，全是只出报告（`fix=false`），分数无差别；七开关全开组逐题查（research/2026-12-17-swa-harm）：它拿的是事件副本、在诊断之后跑，不可能改变结果。手动命令（2026-12-02 生产用过）、事故手册草稿、SLO 修复插件依赖它，用户 2026-12-17 定不删。 |
| `verify.regression_lag_aware`（R3） | `option`（默认关） | 2026-12-16 用模型 46 题 × 3：看守撤回 对照 2/138 → 开 0/138，基数太小定不了效果（gen2/RESULT-night-1216-model §1）；历史撤回审计误撤嫌疑 14%，全在一道题。用户 2026-12-17 定保持关。 |
| `kube_state.without` | `option` | 拿掉部分证据做对照的**实验工具**（`ZOO_EVIDENCE=off` 用它），本来就不是要推广的行为。 |
| `ledger.cases` | `option` | 只是把结果连同案例存进账本（数据类别标在案例上），和 `regression`、`trace` 一样是存储 / 数据类别的选择，不改诊断和动作；闭环要用时打开。 |

**验证**：重放闸门（改之前的 main 写的语料，294 次处理）0 差异（`verify.cure` 属于验证器，不在重放里，由 `TestCureDefault` 把关）。动物园模板没有写 `cure`，所以从这一版起动物园的运行都记 `cure`；要"关"写 `verify: {cure: false}`。`ZOO_GEN1_FIXES=resolved` 照旧写 `cure: true`（和默认相同）。

### 6.41 回退看守的撤销要复查（`verify.revert_review`，2026-12-17，默认关，登记未验证到 2027-01-31；契约 1.8）

**起因**：数据仓库 2026-12-16 的审计（7732 次运行，回退看守撤销 154 次）有 22 次（14%）像是撤错了，全在同一种情况：修好之后被修的服务自己要一段时间才稳（数据库大版本升级题），这段时间里的告警被当成"修坏了"。温室实验的结构性结论之一是"撤销 / 降级不能是终局，要回头复查"。以前撤销之后没有任何东西再看它：撤得对不对，经验库和计数器都不知道，原事件也不会再提同一个修法（它在已试列表里）。

**做法**（只用平台自己的信号，和题目无关）：
- 回退看守开撤销事件时（`openRevert`），开关开着就在撤销事件的症状注解上记下复查要用的东西：看守点名的新告警（`remedy.revert_alerts`，告警身份同 §6.3 回退检测：告警名 / 对象）、原事件触发告警的查询（`verify.TriggerQuery`）、数据源、被判回退的那条结果（JSON）。
- 撤销事件进入验证（撤销已上线）时，每一轮记下上线时间（`remedy.revert_live`；内核在验证结束时会清掉 `LiveAt`，所以复查自己记）。
- 撤销上线满 **2 个 settle**（默认 settle 10 分钟；第一个 settle 让告警消下去，第二个用来看）后复查（`verifycheck.ReviewRevert`）：
  - 看守点名的新告警在 [上线 + settle, 现在] 里还响过（`max_over_time(ALERTS{…namespace…}[…])`，按同一告警身份比）→ 撤销没让它们停，**不是修法引起的**：撤销错了；
  - 原事件的触发告警在同一个窗口 [上线 + settle, 现在] 里响过（`max_over_time((TriggerQuery)[…:30s])`；又出现，或撤掉修法后一直没停）→ **修法当时是有效的**：撤销错了。2026-12-18 以前这个窗口从撤销上线那一刻算起，原告警还没消完（数据库还在按对的修法恢复，撤销后约 40 秒才灭）也算"又响了"，复查偏向判撤错（rr2-pg-on 实测）；
  - 都没有 → 撤销对了。
  - 查询出错：下一轮再问；到期后再过 2 个 settle 还不行，记 `inconclusive`，不写结果。
- **记账**：经验库多一条结果，状态 `revert-wrong` / `revert-confirmed`（契约 1.8，新的状态值，老版本的读者当作"未解决"，不算修好），键是 `<事件>.review`（不覆盖原事件自己的结果），抄下被判回退那条的提案、类别、诊断者、模型、条目、操作；说明里写为什么。**计数器**：同一事件同一提案有 `revert-wrong` 时，那条 `regressed` 不算失败——按操作的精度（`gate.OpPrecision.Stats`）不计样本；知识库统计（`remedy knowledge stats`）只算命中、不算验证（总数里列 `reviews` / `wrong_reverts`）；复查结果自己哪里都不计。`revert-confirmed` 什么都不改。
- **撤错了 → 把修法还给原事件**（`WithFixBack`）：修法从原事件的 `previous_fixes` 拿掉，已试列表里那一条的结果改成 `revert-wrong`（模型重新诊断时看得到"上次撤销是错的"）；原事件是 `report-only` / `not-effective` 且没有别的未结事件占着同一症状时，重新打开诊断；别的状态只拿掉已试、不动状态；已解决的不动。**同一事件同一修法只还一次**：已经有一条 `revert-wrong` 的，第二次只记录（不会无限"修 → 撤 → 修"）。
- 修法再提时要开新的 PR：开关开着时，提案器对所有根治修法（不只是没有字段的）都在分支已有合并的 PR 时换新一轮编号（`propose.Proposer.RoundAfterMerge`，`-r2`、`-r3`…）。
- 加载检查：必须开着回退看守（`verify.regression_watch` 或 `verify.trigger`）。
- **撤销没上线（2026-12-18 补）**：撤销事件自己可能停在 `report-only` / `rejected` / `no-fix`，撤销从没上线——比如动作白名单不放行任何止血（`mitigations: []`，动物园的 v2 白名单就是这样），或者人关掉了撤销 PR。这时修法**一直在线上**，原来的复查（从撤销上线算）永远等不到起点。现在改为从回退看守下判断的时间（撤销事件症状的 `starts_at`）算，记 `remedy.revert_kept`，满 2 个 settle 后看修法本身：看守点名的新告警在 [判断 + settle, 现在] 里**全停了**（修法一直在，告警自己停了）→ 回退判断错了，`revert-wrong`；还有一个在响 → `revert-confirmed`。触发告警这时不看（修法在线上，它说明的是修法管不管用，不是回退是不是修法引起的）。撤错时只把修法从已试列表拿掉、已试结果改成 `revert-wrong`，**不重开原事件**（修法还在线上）。
- 动物园：`ZOO_REVERT_REVIEW=on` 写 `verify: {revert_review: {settle: 3m}}`（撤销上线 6 分钟后复查；撤销没上线时从回退判断起 6 分钟）；有待复查的撤销事件时运行不算结束（`server.ReviewPending`，仍受题目时限）。`ReviewPending` 直接从事件读：撤销已上线，或撤销事件已经停在上面三种状态之一而撤销没上线，都算待复查——不等复查那一轮先记下注解（2026-12-17 版只认"已记下上线时间"，撤销没上线时永远不是待复查，运行在撤销后 94 秒就结束了：评分 2026-12-18 第 4 组）。

**内核**：`internal/server/server.go` +3 行（`Deps.RevertReview` 一个字段和它的注释；`act` 在验证之后调用一次 `reviewReverts`，关着时什么都不做），4266 → 4269。其余在 `internal/server/revertreview.go`（胶水）、`internal/verifycheck/revertreview.go`（复查的查询和判定）、`internal/server/regression.go`（关着时注解是 nil）。

**验证**：重放闸门（a09ae6d 的 main 写的语料，7 个变体共 294 次处理）开关关着 0 差异。新测试：`TestRevertReviewWrong`（新告警还在 → `revert-wrong`、键 `inc.review`、原事件重开、已试拿掉；第二次撤错只记录）、`TestRevertReviewReturnedAndConfirmed`、`TestRevertReviewOff`、`TestRevertReviewOtherIncident`、`TestRevertReviewConfig`、`TestReviewRevert`、`TestOpStatsWrongRevert`、`TestStatsWrongRevert`、`TestRoundAfterMerge`、动物园开关 `TestSwitchKnobs`；2026-12-18 补 `TestRevertReviewKept`、`TestReviewPendingStates`、`TestReviewRevertKept`。

### 6.42 合成数据实验里 AI 和人有同样的权限：直接操作与自由修复（`live_actions` / `free_repair`，2026-12-17，用户决定；默认关，登记未验证到 2027-01-31）

**用户决定（2026-12-17）**：在合成数据的实验环境（`data_class: synthetic`）里，平台的 AI 和人类运维有**同样的权限，包括写**。不预先加限制；只保留两样：① 每个动作都记录（审计，永远不关）；② "全权限"只在配置写了 `data_class: synthetic` 时才被接受——真实数据的实例不变，产品默认仍然保守。起因：dev4 里 24 道题人类的修法是清楚的（重建 postgres / worker 的 pod、发 SIGCONT、prlimit、在 pod 的网络命名空间里改回 sysctl、DBA 执行 SQL、删掉孤立的 CronJob / MutatingWebhookConfiguration、修改准入策略、删掉 metricRelabelings 的丢弃规则、读进程的环境变量并删 Secret 里的键），但平台只能撤销提交 / 重新同步 / 回滚，这些题只能只出报告。§0.4「对被观察的系统只读、唯一的写是 PR」对合成数据实例不再成立；对其他实例照旧。

**操作**（修复插件 `live`，`internal/fixer/live`，进程内执行，不是外部可执行文件；字段都是标量）：

| 操作 | 做什么 | 字段 |
|---|---|---|
| `restart` | Deployment / StatefulSet / DaemonSet 做 rollout restart；Pod 只在有控制器拥有时删掉让它重建（裸 pod 拒绝：删了就没了） | kind, name, namespace |
| `exec` | 在容器里执行一条 shell 命令（psql 执行 SQL、sysctl、prlimit、kill -CONT …） | kind, name, namespace, container?, command |
| `k8s-delete` | 删一个任意种类的对象（集群级对象 namespace 写空） | kind, name, namespace |
| `k8s-patch` | 给任意种类的对象打补丁（merge / json / strategic） | kind, name, namespace, patch_type, patch |
| `free` | 自由修复会话（见下） | 诊断结论 |

记录里是 `live/<操作>`。每个操作还可以带自己的**原因检查**（`check_source` / `check_query` / `check_expect`），提案把它放进 `verify.cause`。

**谁提出操作**：
- `live_actions`：诊断结束后（规则或模型），如果有结论、不是"不是故障 / unknown"，但平台没有能做的修改（只出报告或没有修法——数据库内部、游离对象、准入对象、进程状态……），再问模型一轮（`ai.LiveAction`，不占 `max_turns`）："人类运维现在会做的那一个操作"，或者没有。平台只检查形状（操作名、对象名、JSON 补丁），然后照常过内核的安全闸口（操作表、白名单、重复上限）。白名单不允许的（例如默认白名单 `db_internal: []`）→ 只出报告。规则目前没有用这些操作的。
- `free_repair`：同样的时机，不问具体操作，修法是 `live/free`——一个自由修复会话。两个开关不能同时开（两组对照）。

**怎么执行**：有仓库对象的照旧走 PR（撤销提交、重新同步——这些不是 `live` 的操作）；`live` 的操作没有仓库对象，**直接执行**（`propose.Opener.Direct`）：插件执行并写审计，事件拿到一个"在执行那一刻已合并"的 PR 记录（`internal/forge/direct`：伪仓库 `live:<namespace>`，id 里带时间，不需要状态），之后和合并的 PR 完全一样：上线时刻、确认（症状消失 + 工作负载健康 + 回退监视 + 有原因检查时原因检查）、重复上限和速率上限（都按事件的 PR 记录计数，所以直接操作也被计数；A3 的 namespace 风暴上限同理）。回退监视发现变差时只记 `regressed`，不自动撤销（直接操作没有可以 revert 的提交）。确认条件：类别的默认值 → `verify.fallback` → 本节的 `verify`（触发告警停了）；都没有就不执行。L0 结论（数据库内部等）带着通过闸口的 `live` 修法时进入提案，不再停在 no-fix（`server.go` 一行条件）。

**自由修复会话**（`live/free`，`internal/fixer/live/free.go`）：模型拿到一个终端——沙盒目录（HOME 也在里面）、这条线的 kubeconfig 副本（当前 namespace = 这条线的）、kubectl exec 进任何 pod、gitops 仓库的克隆（改了仓库声明的对象时请它也提交并推到 `remedy/free-*` 分支，便于审查和撤销；不强制）——每轮执行一条命令，**任何命令都行，没有禁止清单**，直到说完成、放弃，或者用完步数 / 时间（默认 20 条、10 分钟，每条 60 秒）。模型后端只有文字进出（`eval/openai-model.py` 不传 tools），所以协议是"每轮一个 JSON"：`{"cmd": …}` / `{"done": true, "summary": …, "check": {…}}` / `{"give_up": …}`。至少执行了一条命令就当作已经改过系统、照常确认；一条都没执行 → 插件拒绝（只出报告）。完成时给的原因检查放进 `verify.cause`。
- **记录**：每条命令执行前写一行（intent）、执行后写一行（result：退出码、输出、用时），审计日志 `<state>/live-audit.jsonl`（可配置）；写不进去就不执行。命令和输出里的口令类值按 `regress.RedactText` 遮掉，模型看到的是原文（合成数据）。
- **污染检测（只检测，不阻止）**：每条命令读一遍（小的 shell 词法分析：引号、运算符；`kubectl exec … --` 之后的部分算在 pod 里）——碰到别的线的 namespace（`-n`、`/namespaces/<ns>/`、`.<ns>.svc`）、`-A` 加写操作、别的 kubeconfig / context / server / token、沙盒外的主机路径、家目录、ssh / docker / k3d / sudo / kill 等主机工具、往主机上的服务写（curl -X POST localhost）——就把这次运行标成污染：审计行里写原因，`<state>/contaminated` 记一行；动物园 runner 看到它把这道题标成 `invalid: contaminated: …`，评分不算。集群级对象（webhook、ClusterRole）不算污染（场景本来就会造它们）。局限：只看命令行本身，在沙盒里写好脚本再执行时看的是写脚本那一条。

**证据**：`exec_evidence: true` 加一个来源 `exec`（`internal/source/kexec`）：`exec:<kind>/<name>[@<container>] <命令>`，诊断（模型可以查，例如读 `/proc/<pid>/environ`）和原因检查都能用；值 = 输出开头的数字，否则输出行数；每次查询也写审计。

**配置**（只在 `data_class: synthetic` 下接受；缺 `ai` 一节、缺 kubeconfig、缺 `verify` 都拒绝启动）：
```yaml
live_actions: {kubeconfig: …, namespace: …, exec_evidence: true, verify: {source: prometheus, within: 12m, hold: 2m}}
# 或
free_repair: {kubeconfig: …, namespace: …, foreign_namespaces: '^storefront-.+$', repo: …/gitops, exec_evidence: true,
              steps: 20, budget: 10m, command_timeout: 60s, verify: {source: prometheus, within: 12m, hold: 2m}}
```
**白名单 v3**：动作写 `"*"` = 所有动作、所有操作（在 `mitigations` 里 = 所有止血操作），`decide.ActionAll`；只在 `data_class: synthetic` 下接受（`checkLive`）。"所有位置 × 所有操作"的写法：`{default: ['*'], mitigations: ['*']}`。也可以只列 `live/exec` 这样的单个操作。

**动物园**：`ZOO_LIVE_ACTIONS=on` / `ZOO_FREE_REPAIR=on`（一次一组），配合 `ZOO_ACTION_ALLOW` 指向 v3 白名单。

**内核**：`internal/decide/allow.go` 加 `ActionAll`（+3 行），`internal/server/server.go` 改一行条件；4266 → 4269 行。**验证**：重放闸门（改之前的 main 写的语料，294 次处理）0 差异；开关关时各处不变。


## 7. 架构

```
remedy-platform
├─ core（Go，单一二进制 `remedy`）
│   ├─ intake         接收症状（Alertmanager webhook / 定时扫描）→ symptom/v1，合并同源症状
│   ├─ diagnose       规则引擎（rule/v1）；未命中 → AI 诊断（只读工具 + 证据复核）
│   ├─ propose        diagnosis → proposal；去重、限流、拒绝记忆
│   ├─ verify         合并后的效果确认
│   ├─ store          进行中的状态：SQLite；经验库：私有 Git 数据仓库（见 §7.2）
│   └─ exporters      Prometheus 指标（自身的准确率、MTTR）· 通知
├─ plugins（独立进程，stdin/stdout JSON，契约 plugin/v1）
│   ├─ source-*       alertmanager, prometheus, loki, tempo, capture-store
│   ├─ context-*      gitops-history, factory-manifest（读 `factory export`）, recent-change（§6.7）, k8s-readonly
│   ├─ fixer-*        api-factory（改设计书）, gitops（改 manifest/values）, issue（开 issue + 失败的测试草稿）
│   └─ notifier-*     webhook, slack, speakd
├─ rules/             通用规则（产品自带）；使用方的规则放在使用方的仓库
└─ contracts/         所有版本化 JSON Schema
```

插件协议沿用 handover-platform §5.1 的做法：独立可执行文件、先回答 `capabilities`、凭据只写引用不进契约。

**同一 workload 的同类告警共用一次诊断**（2026-12-07，`internal/cascade/correlate.go`；2026-12-14 起是进口扩展点的默认准入策略的一部分，§6.30）：一个故障常让同一个 workload 响好几条 SLO 告警（可用性、延迟、SLI 缺失），各开一个 incident、各做一次完整诊断（证据一样，结论有时还互相矛盾）。同 namespace、同 workload、都是纯服务级（SLO 烧、SLI 缺失、流量掉、消费滞后）、起点相差不超过 `cascade.window` 的 incident 成一组：最早的是 lead，单独诊断；其余的等它，之后以 report-only 收尾，`Diagnosis` 是 lead 的拷贝，`source: "correlated:<lead id>"`（没有模型调用、没有成本、没有自己的修法），自己的告警消除时关闭。不跨 workload、不跨 namespace（调用方和被调用方证据不同）；对象状态类症状（crash、not ready）不参与；lead 结束（resolved / rejected / not-effective）而兄弟的告警还在响 → 兄弟单独诊断。`cascade.correlate: false` 关闭。

### 7.1 和现有平台的分工

| 平台 | 在这个闭环里的角色 |
|---|---|
| slo-platform | **症状来源**（SLO 消耗告警、外部探测）；SLI 缺失时**修复对象**：定义一侧的缺口改它的实例定义（`<app>/app.yaml`，§6.11） |
| api-factory | **修复对象 + 信号来源**：提供 `/metrics`、`factory export` 清单、（M3 起）错误记录；接收设计书 PR 并走自己的闸门 |
| docs-platform | 信号来源（规格文字与实现的偏离）→ L2 文字修正提案；同类事件的 runbook 草稿交给它保鲜（§6.12） |
| handover-platform | 信号来源（交接异常）→ 诊断后多为 L0 / L3 |
| security-platform | 不接入（安全事件有自己的流程和权限要求） |

**api-factory 不需要为此改架构。** M0–M2 只用它已有的指标和清单；M3 的错误记录是 api-factory 自己的功能（另提 PR，另批准）。


### 7.2 数据放在哪（⚖️ 2026-11-30 决定）

按「丢了能不能重建」分成两类：

| 数据 | 放在哪 | 理由 |
|---|---|---|
| **进行中的状态**：未关闭的事件、去重缓存、限流计数、待确认的 verify | 运行环境里的 **SQLite**（lab 集群的 PV） | 读写频繁；丢了最多重开几个提案，可以从开着的 PR 和告警重建 |
| **经验库**：关闭事件的 outcome、案例 `case/v1`、规则实例、拒绝记录、准确率流水 | 私有 Git 数据仓库（数据仓库，由使用方自己持有；和 security-platform 的私有数据目录同样的做法） | 这是平台最值钱的资产：要能审查（人能看 diff）、有历史、和集群分开备份 |

- 事件关闭时，平台把它的 outcome 和案例写成文件，**通过 PR 提交到数据仓库**。经验进库也要经过人的眼睛。
- 产品仓库（`remedy-platform`）只放通用规则和代码；使用方的规则实例、案例都在数据仓库里。
- 这样也避开了个人 GitOps 平台已知的缺口「备份在集群内」：集群坏了，经验库还在。
- **人工标注 `remedy label`**（2026-12-01）：准确率闸门只读默认分支上 `human: correct | incorrect` 的 outcome，而每个 outcome 都在自己的经验库 PR（`remedy/ledger-<事件>-<状态>`）上等合并。`remedy label list` 列出待标注的（未合并的 + 已合并但 `human` 为空 / `unknown` 的，`--all` 全部），带类别 / 修复层、诊断者（规则 id / 模型，需 store）、报告路径；`remedy label set <事件> correct|incorrect|unknown [--note] [--actual 类别]` 在 PR 分支上写 `human`（`human_note` / `actual` 两个可选字段，`note` 仍归平台）再合并，已合并的直接提交到默认分支；`show` 打印 outcome 和报告。只有本地 git 经验库由这条命令合并（人在命令行上的明确操作）；GitHub 上只提示「请人在 GitHub 上合并」，绝不代为合并。

---

### 7.3 内核与插件的边界（架构第 2 版"精简内核"，2026-12-14）

**内核**是每个故障都要经过、负责守安全的那一小块（架构第 2 版 §3）：循环对流水线的调度、决策与安全规则、诊断环节的编排和准确率闸门、验证门槛。内核的范围只在一处定义：`internal/arch/kernel.go`。

| 部分 | 内核（计数） | 已搬出 |
|---|---|---|
| 循环 `internal/server` | `server.go`、`admission.go`（准入循环、应用准入决定）、`locks.go`（并发、同一对象一次一个修改、绑定到根因的结果）、`concurrent.go`、`supervise.go`；`internal/admission`（进口扩展点的接口）；`internal/pipeline`（诊断流水线） | 升级模型配置（并入 `ai.go`）、级联 / 诊断配置（并入 `config.go`）、诊断后的漂移调和调用（`ai.go` 的 `reconcileDrift`）；根因优先排序、级联暂缓、同一 workload 共用诊断、静置 → `internal/cascade`（§6.30，胶水 `cascade.go`） |
| 决策 `internal/decide` | 词汇（where / origin / vocab）、动作策略档位、类别策略、白名单 `AllowPolicy`（`Apply` + `Final`） | 轴规则 → `internal/axisrules`：平台事实（`Facts`、来源判断、修法范围、漂移表）、`fixes_2026_12_14` 开关组、1.1 旧类别名、`Decide` / `Expected`、`PlatformFix` |
| 诊断 `internal/diagnose` | `diagnose.go`：规则 → 模型兜底 / 不用模型的环节 → 闸门 | 同包未计：`rules.go`（规则环节自己的后处理）、`cases.go`（离线案例工具）；拆成独立包要等 A1 的环节接口 |
| 验证 `internal/verify` | `verify.go`、`checks.go`、`sanity.go` | 工作负载健康检查、合并后回退监视 → `internal/verifycheck`（内核接口 `HealthChecker` / `RegressionWatcher`）；同包未计：`discriminate.go`（区分性 / 根除记录）、`hold.go`（保持状态的存储） |

**自动检查**（`go test ./internal/arch`）：
- 内核行数（非测试行）超过 5000 行（2026-12-14 由 3000 调到 4000：监督、环节调度、重启上限都属内核职责；2026-12-15 调到 5000：仲裁之后只剩约 13 行，安全规则做成数据也属内核）时**测试失败**（2026-12-17 A6 起；以前只警告；`-v` 打印各部分行数）；
- 内核文件不准导入插件包（`internal/ai`、`internal/axisrules`、`internal/context`、`internal/verifycheck`、`internal/source` 等）；现有的例外列在 `KnownDebt`，只能减少（例外消失而没删会失败）；
- `internal/decide` 不准导入 `internal/ai`（没有例外）。
- **持续集成**（`.github/workflows/ci.yml` 的"architecture checks"一步，2026-12-17 A6）：单独跑内核行数 / 导入检查（打印内核行数和上限）、开关登记表的覆盖和到期检查（§7.5），并打印 `remedy switches` 的第一行（各状态的开关数）；这些测试也在 `go test ./...` 里，单列一步是为了失败时一眼看出是架构检查，并在每次运行里公布"还剩多少开关"。

**重构的回归闸门**：`REMEDY_REPLAY_CORPUS=<目录> go test ./internal/server -run TestReplayCorpus` 在重构前写一次重放语料（仓库自带的案例在规则 PR 模式 / 只出报告模式 / 开关全开 / 不用模型的环节下各跑一遍，加上用脚本模型的 AI 路径），`scripts/replay-gate.sh <目录>` 用每一步的二进制重放，有差异就失败。验证器不在重放里（重放只到诊断和决定），由它的单元测试把关。

### 7.4 安全策略：一节、有版本的数据（架构第 2 版 A3，2026-12-15）

内核执行的每条安全规则，参数都在 `remedy.yaml` 的一节 `safety_policy` 里（`version: remedy.policy/v1`，必填；`internal/server/policycfg.go`）。不写的项 = 今天的缺省；旧键照读，映射进来；同一项在两处都写 → 加载失败（只能写在一处）。

| 项 | 旧键 | 缺省 |
|---|---|---|
| `tier` | `action_policy.tier` | default |
| `allow` | `action_policy.allow` | 关 |
| `revert_only_cause` | `action_policy.revert_only_cause` | 有 `workload_spec` 时 true，没有时 false（2026-12-17，§6.38） |
| `revert_network_fields` | `action_policy.revert_network_fields`（§6.36） | false（关时不出现在 `policy show` 里，摘要不变） |
| `repeat` / `intensity` | `restart_limit.repeat` / `.intensity` | 关 |
| `storm`（A3，2026-12-17） | `restart_limit.storm` | 关（关时不出现在 `policy show` 里，摘要不变） |
| `max_attempts` | （无，原来只在代码里） | 2（≥ 1） |
| `prs_per_repo_per_day` | `limits.prs_per_repo_per_day` | 3（≥ 1） |
| `accuracy_gate` `{window, min_samples, threshold}` | （无） | 30 / 20 / 0.90 |
| `op_precision` | `gate.op_precision` | 关 |
| `needs_human_fields` / `mitigation_only_ops` | （无） | 只能往 `policy.DefaultOps` 里加 |
| `cluster_wide_reads` | （无；原来总是开） | 按数据类别：synthetic 开，personal / production 关 |

`remedy policy show [--config]` 打印生效的策略（每一项的值，不论来自这一节、旧键还是缺省）、没有参数的规则（永不合并、只读观察、模型修法只能是声明过的操作、闸门出错即只出报告、L3/L4 不开 PR、实验开关的条件）和摘要（sha256 前 16 位）。没有参数的规则不能用配置关掉。

**内核的安全闸口**（`internal/policy/check.go`，内核只算这一个文件）：`policy.Gate.Check` 在每次可能提出修改之前过一遍——诊断之后、插件拒绝后改稿之后、被推迟的提案重提之前（`server.check`，三处都走它）——不论修法是谁给的（规则、模型、不用模型的环节、平台自己的重新同步）。依次：① 操作表（`policy.DefaultOps`，模型的词表 `ai.FixOps` 读同一张表，测试保证一致）：只作止血的操作（`gitops/rollback`、`gitops/scale-out`）不能当根因修法；只能由人填的字段（`api-factory/append-example` 的 `结果`）必须留在 `needs_human` 里；`safety_policy.needs_human_fields` / `mitigation_only_ops` 只能往表里加，不能删。② 白名单（`decide.AllowPolicy.Final`）。③ 重复上限与升级阶梯（`decide.RepeatLimit`），④ 风暴上限（`StormStop`，§6.31 A3 补完）。拦下根因修法 → 只出报告并写明理由；拦下止血 → 止血只出报告，根因照走。通过的诊断原样不动。实验开关的条件（档位 lab、`gate.lab_bypass`、`verify.hold / within`）只在 `policy.Lab` 定义一次（加载时检查，不算内核）。`port.Forge` 没有合并方法，由 `internal/arch` 的测试保证。


### 7.5 开关的寿命：登记表与到期日（架构第 2 版第 6 步：开关清理之三，2026-12-15）

开关只在两种情况下存在：它是**真正的配置选择**（数据类别、环境、成本、实验室），或者它是**还没测过的实验**。后一种不能无限期地挂着。`remedy.yaml` 的每个行为开关都登记在代码里的一张表上（`internal/server/switches.go` 的 `Switches`），每条写明键路径（`safety_policy` 里的同一设置作为别名）、状态、负责人（`maintainers`）和一句说明：

| 状态 | 含义 | 数量（2026-12-15） |
|---|---|---|
| `default` | 默认开，开关留着是为了能关掉（`domain.enabled`、`cascade.hold` 等；2026-12-17 起加上 §6.38 的三个和 §6.40 的 `verify.cure`） | 13 |
| `option` | 真正的配置选择，保持现状（数据类别、实验室、观测范围、成本、存储；2026-12-17 起加上 §6.40 的四个） | 36 |
| `unverified` | 没测过或等着测；**到期日 2027-01-31** | 29 |

`unverified` 分三类：① 第一版就有、从没测过：`consistency`、`horizontal_scan`、`observability_gap`、`gate.op_precision`、`propose.partial_revert`、`kube_state.without`、`knowledge_runtime.shadow`（§7.6 第 5 步）、`verify.fallback`（§6.39，2026-12-17 加）、`action_policy.revert_network_fields`（§6.36，2026-12-16 加；`action_policy.revert_recent_commit`（§6.37）2026-12-16 加、2026-12-17 改为默认，见 §6.38）；和 `action_policy.revert_upstream` 一起曾共 22 个，2026-12-16 删掉 `ai.samples`、`peer_diff` 后 20 个，见 §6.34）；② 大测时量：`restart_limit.repeat` / `.intensity`、`pipeline.arbitration: conservative`、`differential`、`dep_localization`；③ 闭环阶段量：`verify.discriminating`、`verify.cure`、`gate.exclude_rollout_cures`、`verify.trigger`、`ledger.cases`（2026-12-16 加）；`action_policy.revert_only_cause`、`verify.revert_cause` 2026-12-17 改为默认（§6.38）。2026-12-17（§6.40）：`verify.cure` 改为默认，`observability_gap`、`kube_state.without`、`ledger.cases`、`verify.regression_lag_aware` 改为选项，剩 19 个。2026-12-17 加 `intake.merge`、`intake.storm`（A5，②类），21 个。2026-12-17 加 `restart_limit.storm`（A3，②类），22 个。同日 §6.41 加 `verify.revert_review`，23 个。同日 §7.6 加 `knowledge_policy.dormant`，24 个。同日 §6.42 加 `live_actions`、`live_actions.exec_evidence`、`free_repair`、`free_repair.exec_evidence`（只限合成数据），28 个。加 `recent_change.revived_replicasets`（重新扩容的旧 ReplicaSet 也算一次发布），29 个。到期前要决定：改成默认、留作选项，或者连代码一起删（§6.34 的做法）。

- **加载时**：配置打开了 `unverified` 开关，每个开关记一行 WARN（开关名、到期日、负责人）。行为不变，不失败。
- **自动检查**（`go test ./internal/server -run Switch`，属于常规测试）：① 遍历 `Config` 类型，每个布尔键和每个块（指针节，nil = 关）都必须在登记表里，或者在 `notSwitches`（证据来源、症状来源、参数组、开关的容器，各写理由）里——新开关不登记就过不了测试；登记的键必须真的存在。② 今天（UTC）过了某个 `unverified` 开关的到期日 → 测试失败，直到它被决定。其他测试用固定时钟，不依赖今天的日期。
- **查看**：`remedy switches` 按状态分组打印登记表和各状态数量。
- **验证**：重放闸门（f70a357 写的语料，7 个变体共 296 次处理）0 差异；内核行数不变（4146，登记表不在内核里）。

### 7.6 知识库：条目、状态、来源（架构第 2 版 A4，2026-12-15；第 1 步：只读的条目视图；第 5 步：影子求值；第 4、6 步：筛选、学来的影子条目、影子统计）

**目标**：规则、判断树、相近故障清单、处置手册、案例特征都是**和代码分开的数据条目**，每条带版本、来源（人写 / 模型学来 / 从案例归纳）、状态（影子 / 正式 / 已降级）、负责人；命中和验证统计从修复结果推算，不写进条目。影子 = 照样求值、只记进留痕、永不下结论；正式 = 下结论；已降级 = 不求值、留作历史。正式条目验证失败一次就退回影子；最近 5 次验证有 2 次失败就降级。转正只经合并的 PR（实验环境自动合并并记录，真实环境人审）；降级可以先在运行时生效，再补 PR。分 6 步做，开影子求值之前每一步都是重放闸门 0 差异。

**第 1 步（本节）**：`internal/knowledge`（插件，登记在 `internal/arch` 的 `Plugins` 里，内核不导入它）把今天已有的三种知识读成条目，**一律是 正式、版本 1、来源 人写**，文件一个不改：

| 种类 | 条目编号 | 读自 | 家族 |
|---|---|---|---|
| `rule` | 规则 id（就是诊断里的 `rule`） | `rules:` 各目录（`rule.LoadDir`，和规则环节同一个加载器） | 规则的类别 |
| `tree` | `diffdx:<树名>`（它的候选下结论时 `rule` = `diffdx:<树名>/<候选>`） | `differential.trees`，没写 = 内置的树 | 树的领域 |
| `checklist` | `lookalike:<组名>`（每组是一个领域专家） | `domain.checklist`，没写 = 内置副本 | 组名 |

- 编号重复 = 加载失败（两个目录里有同一条规则，和规则引擎一样）。`runbook`、`signature` 两种已定义，还没有东西产生它们。
- 判断树和清单不论 `differential` / `domain` 开没开都列出；诊断时没有任何代码读这个视图——规则环节、判断树环节、模型的清单照旧各自加载。
- **查看**：`remedy knowledge list [--config remedy.yaml]` 列出每个条目（种类、编号、状态、版本、来源、家族、文件）和按种类 × 状态的计数；`--rules 目录,…` 不读配置，用这些规则目录加内置的树和清单。仓库自带的：规则 18、树 9、清单 3，共 30，全部正式。
- **验证**：重放闸门（024a50d 写的语料，7 个变体共 296 次处理）0 差异；内核行数不变（4146）。
- **第 2 步（2026-12-15）**：诊断、提案的诊断引用、修复结果都带 `entry: <编号>@<版本>`（§6.3 末尾），事件留痕里环节和决定的结论（`verdict.entry`）也带。诊断引擎有一个可选的 `Entry` 函数（内核 +6 行，`internal/diagnose/diagnose.go`），由服务器按引擎自己的规则和（开着时的）判断树接上（`internal/server/knowledge.go`）；两处结果的构造（`server.go`、`verify.go`）只是照抄。重放比较时，录下的结论里没有、重放时才有的 `entry` 不算差异（`trace.AddedLater`），录下了就照常比较。验证：3379cb2 写的语料（296 次处理）重放 0 差异；不忽略时正好 246 处差异，全是 `verdict.entry`（决定 122、引擎 122、判断树环节 2），别的没有变；新写的语料（带 `entry`）重放也是 0 差异。契约升到 1.3（只加了可选字段；`schema` 的值仍是 `outcome/v1` 等）。
- **第 3 步（2026-12-15）：文件带信封**。产品自带的规则（每个文档一个）、判断树（每棵一个）、相近故障清单（顶层 `knowledge:` 列表，每组一个）在正文前带 `knowledge/v1` 信封：编号、种类、版本 1、正式、人写、负责人 `maintainers`、家族（规则的类别、树的领域、组名）、空的筛选结果和历史。信封的类型在 `internal/contract/knowledge.go`（`KnowledgeEnvelope`），规则的信封是 `rule/v1` 的可选字段 `knowledge`（契约 1.4，`contracts/rule.schema.json`），树和清单的信封是各自格式的可选键。三个加载器检查信封（`schema`、种类、编号与正文一致、状态、来源）；**没有信封照常加载**，当作正式、版本 1、人写——使用方数据仓库的 `rules/` 和旧部署不用改。信封只描述条目，不参与求值，正文逐字节没变。
  - **相近故障清单只剩一份**：`eval/discriminate/k8s-lookalike.yaml`，由它自己的包嵌入（`eval/discriminate`，`discriminate.Lookalike`），服务器的内置清单就是它（原来的副本 `internal/server/domain_lookalike.yaml` 删除）；配置、动物园和评测仍按原路径读。测试保证嵌入的内容和文件逐字节相同。`remedy knowledge list` 里清单条目的来源随之从 `builtin:domain_lookalike.yaml` 变成 `builtin:k8s-lookalike.yaml`，其余各列不变。
  - **判断树的哈希只钉正文**：`trees_pin_test.go` 算哈希前去掉顶层 `knowledge:` 一块，钉住的值没有改——证明九棵树的正文没变；以后改状态、历史不会碰它。
  - **验证**：b5eb8cd 写的语料（296 次处理）重放 0 差异；`remedy knowledge list --rules rules` 前后都是同样的 30 个条目（种类、编号、状态、版本、来源、家族相同；只有清单三行的来源文件名变了）；内核行数不变（4152）。
- **第 5 步（2026-12-15）：影子求值**。开关 `knowledge_runtime.shadow`（默认关，登记为 `unverified`，到期 2027-01-31；单独一节，不和第 3 步规则 / 树 / 清单文件里的 `knowledge:` 信封混用）：
  ```yaml
  knowledge_runtime: {shadow: true, overrides: knowledge-overrides.yaml}   # overrides 可不写
  ```
  - **关**：和以前逐字节相同（状态函数是 nil，各环节和流水线都不看状态，诊断和结果里没有 `shadow`）。
  - **开：各环节只在正式条目里挑**（在内核外）。规则环节：已降级的规则**不求值**（不查证据，每条规则的结果里写明已降级），就像没加载；影子规则照常求值，命中了也**不参与挑选**（同优先级冲突也只在正式规则之间算），挑出的是命中的正式规则里优先级最高的——所以把 X 调成影子或降级，同时命中的更低优先级的正式规则 Y 照常下结论，不会被连带关掉。判断树环节：正式的树照常求值；已降级的树不加载；影子的树另外单独求值，它们得出结论时记下来（单独求值是近似：和正式的树"互相打架"的情况不算）。
  - **影子记录**：影子条目**本会胜出**时（规则：比挑出的正式规则优先级高，或者没有正式规则命中；判断树：影子的树自己得出结论），把它的结论摘要记下：`{entry, category, where, origin, culprit, fix}`（契约 1.5 `contract.Shadow`，`fix` = `<插件>/<op>`，`culprit` = `culprit_object`，没有就是诊断目标）。记录随环节结果交给流水线（`pipeline.Result.Shadow`），流水线汇总（`Outcome.Shadow`）并逐条写进留痕事件 `shadow`（重放不比较）；诊断引擎把汇总写进诊断的 `shadow`，结果 `outcome/v1` 从诊断照抄 `shadow`（服务器和验证器两处）——**不开留痕也有记录**，`remedy knowledge stats` 之后可以拿影子结论和结果里验证过的原因比对，决定转正。同一工作负载复用的诊断（`correlated:`）清掉 `shadow`，只在领头的事件上算一次。只是信息，没有任何代码按它决定。
  - **内核兜底**：流水线（`internal/pipeline` 的 `RunWith`）对不用模型的环节的结论再查一次状态：影子 → 改成弃权并记影子记录；已降级 → 弃权、不记。各环节已经只在正式条目里挑，这里正常不会触发，是纵深防御。模型环节（`supervise.AI`）永远不看状态。
  - **状态从哪来**：知识集合（第 1 步，今天全是正式；第 3 步加信封后读文件里的 `status`），加上可选的**覆盖文件** `knowledge_runtime.overrides`（相对配置文件的路径），让实验环境不改产品文件就能把产品自带的条目调成影子或降级：
    ```yaml
    schema: knowledge-overrides/v1
    overrides:
      - {id: drift-resync, status: shadow, reason: 实验环境先观察, date: 2026-12-15}
    ```
    每行必须有 `id`、`status`（active / shadow / demoted）、`reason`、`date`（YYYY-MM-DD），同一 id 只能出现一次，未知字段拒绝。加载配置时对照这份配置的全部条目（`remedy knowledge list` 的那些）检查：**未知的 id 拒绝**；**只能往下调**（正式 → 影子 → 降级），往上调（降级 → 影子、任何 → 正式）拒绝——转正只经合并的 PR。覆盖文件的加载和检查都在内核外（`internal/knowledge/overrides.go`、`internal/server/knowledge.go`）。
  - **出错时关死（fail closed）**：开关开着时，加载配置就检查这份配置的条目能组成集合（编号不重复）、覆盖能用上，不行就拒绝加载。万一运行时还是失败（条目组不成集合、覆盖用不上）：记一行 WARN，**所有条目当作已降级**——规则一条都不求值，不用模型的环节的结论都当弃权；判断树一棵都不下结论。宁可不下结论，也不让本该是影子或降级的条目下结论。
  - **内核改动**：`internal/pipeline/pipeline.go`（状态钩子、两个状态常量、`Result` / `Outcome` 的 `Shadow`、汇总和留痕、`byStatus`）、`internal/diagnose/diagnose.go`（三种诊断带上 `Shadow`）、`internal/server/server.go`（结果照抄，改一行）、`internal/verify/verify.go`（结果照抄），内核 4152 → 4193 行。
  - **验证**：b5eb8cd 写的语料（7 个变体共 296 次处理）在开关关着时重放 0 差异；同一份 `rules-pr` 语料加上开关和一行覆盖（`drift-resync` → shadow）重放：57 次里正好 2 次不一致，都是这条规则的事件——一个没有别的正式规则命中，变成没有结论、只出报告；另一个（Service 被集群外改了）由同时命中、优先级更低的正式规则 `service-misrouted` 下结论（人工修改、只出报告，不再开 resync 的 PR）；其余 55 次一致。新测试：X、Y 两条正式规则都命中、X 优先级高——关：X；X 降级：Y，X 不求值；X 影子：Y，诊断带 X 的影子记录；Y 影子：X，不记（Y 本来也赢不了）；两条都影子：没有结论、两条都记。端到端：影子 → 诊断和结果都带记录、不开留痕也有，没有 PR；未知 id / 往上调 / 缺理由 / 坏日期拒绝；模型环节不受影响。
- **第 4 步之一：统计（2026-12-15，只读、离线）**：`remedy knowledge stats [--ledger 仓库 | --dir 目录] [--config remedy.yaml | --rules 目录,…] [--json]`。结果来自数据仓库默认分支上已合并的 `outcomes/`（`--ledger`：绝对路径 = 本地 git，`owner/repo` = GitHub；都没给 = 配置的 `ledger.repo`），或一个同样布局的普通目录（`--dir`，如 `remedy eval` 导出的）；条目和 `knowledge list` 读法相同。统计是结果的纯函数（`internal/knowledge/stats.go`），按 `<编号>@<版本>` 计：
  - **命中**：结论出自它的诊断，即 `entry` 是它的结果（止血轨道 `track: mitigation` 的结果是止血的，不是诊断的，哪里都不计，只在总数里列出）。
  - **验证**：修法上线后由验证判定的结果（`resolved`、`not-effective`、`mitigated`、`regressed`）；`report-only`、`no-fix`、`rejected` 只算命中。
  - **真修好**：只有 `state: resolved`、`verified` 含 `cause`、且 `cure` 不是 `rollout`（和 `remedy learn --verified-only` 同一判定）。只靠告警消失（`verified` 只有 `symptom` / `trigger`）、或靠换 pod（`cure: rollout`）好的都不算，后者单列一栏 `ROLLOUT`。
  - **验证失败**：`not-effective`、`mitigated`（症状没了、原因还在）、`regressed`；`LAST` = 最近 5 次验证里的失败数 / 验证数。
  - **两档规则会给的状态**（`RULE`，只是显示，什么都不改）：已降级的不变；最近 5 次验证里失败 2 次 → `demoted`；失败过 1 次 → `shadow`；否则照旧。影子条目看影子判断（见下面第 4 步之二）。阈值来自 `knowledge_policy`（没写就是默认值）。条目的信封历史里有进入当前状态的时间时，失败数、`LAST` 和连续判对只从那时起算。
  - 命中为 0 的条目也列出（相近故障清单从不下结论，永远是 0）；结果里有、条目集里没有的编号或旧版本排在后面，状态写 `not-in-set`。
  - **没有条目编号的结果**（契约 1.3 之前的，或本来就没有条目可写的：模型、人）单列为"未归属"，按诊断者 × 类别计数；`by: rule` 的还列出家族等于该类别的规则条目（可能是哪条）。
  - **共用的诊断不计**：共用领头事件诊断的事件（`correlated:`）的结果带 `shared_from: <领头事件>`（契约 1.6，只加字段；内核 `server.go` 的结果构造按诊断的 `source` 填，+3 行）。统计跳过它们（命中和影子判断都只在领头事件上算一次），总数里列为 `shared`。
- **第 4 步之二：阈值成为数据（`knowledge_policy`，2026-12-15）**。和 `safety_policy` 一样是带版本的一节（`internal/server/knowledgepolicy.go`，类型和默认值在 `internal/knowledge/policy.go`）：
  ```yaml
  knowledge_policy:
    version: remedy.knowledge-policy/v1                 # 必填
    candidate: {min_verified_cases: 2, distinct_signatures: 2}
    screen: {max_false_fires: 0}
    promote: {consecutive_correct: 3}
    demote: {shadow_failures: 1, demoted_failures: 2, window: 5}
  ```
  不写的项用默认值（上面就是默认值）；版本不对、取值越界（如 `demoted_failures` 大于 `window`）加载时拒绝。它只是参数，不是行为开关（开关表里列为 parameters）；只有离线命令读它（`knowledge screen` / `stats`、`learn --verified-only`），运行时没有任何东西按它改状态。每次筛选记下 `<版本> sha256:<摘要>`。
- **第 4 步之三：胸腺筛选**：`remedy knowledge screen (--ledger 仓库 | --dir 目录) [--corpus 目录,…] [--config | --rules] [--dry-run] [--json] 候选.yaml…`（`internal/knowledge/screen.go`）。候选是一个规则文件，带信封（状态 shadow 或 demoted；正式的拒绝），`provenance.incidents` 写来源事件（契约 1.6）。三道关：
  - **已验证的来源案例 ≥ 2**：来源事件里结果是真修好（同上判定），且正确类别（人改过的 `actual` 优先）等于候选的类别。
  - **不同特征签名 ≥ 2**：签名 = 症状的 alertname 和种类、目标（种类、命名空间、名称、API）、录下的每个证据值（3 位有效数字）和文本的哈希。同一个事件抄几份只算一个签名。来源事件优先用候选随附的回放案例（`<规则>-<事件>`，带候选自己的证据）签名，没有就用事件自己的案例。
  - **误报 0 次**：在"自己人"上跑候选：数据仓库里**过去正确诊断的事件**（结果给出可靠的正确类别：验证确认的原因，或人的标注）、数据仓库和 `--corpus`（默认 `testdata/cases`）里的**相近、对照、正常案例**（正确类别 = 期望的类别，或期望规则的类别；`no_match` = 什么都不该下结论）。候选在正确答案不同的案例上下了结论就是误报；自己的来源事件不算；缺候选证据、回放不了的案例单列（不算通过也不算误报）；一个都回放不了 → 不通过（没东西可筛）。
  - **结果写回信封**：`screening: {result, reasons, policy, corpus, verified_cases, signatures, cases, unevaluated, wrong_fires, at}` 加一行历史；通过 → `shadow`，不通过 → `demoted`（带理由，命令以非零退出）。只改信封那一块，正文逐行保留。**这里永远不会变成正式**。
- **第 6 步：`remedy learn --verified-only` 产出影子条目**。起草和机械验证照旧；验证通过后，候选成为知识条目（版本 1、状态 shadow、来源 `model`，`ref` = 起草模型，`incidents` = 来源事件）并过胸腺筛选：过去的事件从各自的 bundle 用候选的证据回放（正确类别取自结果），加上 `--corpus` 的案例；阈值来自 `--config` 的 `knowledge_policy`（不给 = 默认；`--min-cases` 不给时 = `min_verified_cases`）。**只有通过的才写进数据仓库**（照旧开 PR，PR 说明多一节筛选结果，信封里带筛选和历史）；不通过的不写、不开 PR，列出理由。不加 `--verified-only` 时和以前逐字节相同（没有信封、不筛选）。
  - **证据只用症状上的平台事实（2026-12-16，`remedy learn --evidence symptom`，默认关）**：bundle 证据（默认）在运行中的平台上没有对应的来源，学到的规则在动物园和生产里都跑不了。打开后，模型只看到每个案例记录下的症状上的 `remedy_*` 标签（上下文插件写的事实：集群状态、最近变更、探针、负载……），规则只能用 `source: literal` 的 `$label_remedy_<键>` 证据和 `label.remedy_<键>` 条件，别的一律退回。引擎直接从症状求值，所以规则在线上按验证时的样子运行。验证和胸腺筛选都在数据仓库案例（`cases/<类别>/<编号>.json`）的症状上离线回放，不读故障包；真实类别未知且诊断也是本类别、或真实类别就是本类别的其他案例只列出、不计。数据规则不变。
  - **没有人工标注也算（2026-12-16，`remedy learn --without-human-label`，默认关，必须同时加 `--verified-only`）**：没有标注员的实验环境里运行器不写标注（答案留在外面当裁判），以前只算标成"正确"的案例，什么都学不到。打开后，没有标注的 AI 案例只要平台验证了"修好且原因确已去掉"（和 `--verified-only` 同一判定）就算；标成"错"的永远不算。这些案例在候选、PR 说明和随附回放案例里注明"没有人工标注"。
  - **按数据分类准入（2026-12-16，`remedy learn --admit-data-class`，默认空，要配 `--evidence symptom`）**：原来的数据规则（只认 GKE 以外的合成 `INC-1*` 故障包）把动物园的案例全挡在外面。列出的数据分类（synthetic / personal / production）里的案例也准入；分类取自案例症状上的注解 `remedy.data_class`，由保存案例的平台实例按自己的 `data_class` 写（告警写不了 `remedy.*` 注解）。原规则不变；不列就不放行；未知分类、bundle 证据下用它都报错。
  - **结果连同案例一起记（2026-12-16，`ledger.cases`，默认关）**：以前运行中的平台只记结果、不记案例（`RecordOutcome(o, nil)`），学习无从起草和验证。打开后每个结果都带一个案例：事件存下的症状（上下文插件跑过之后的，含 `remedy_*` 事实），注解 `remedy.data_class` 写本实例的 `data_class`，不写期望（案例不声称正确答案）。存下的事件本身不改。动物园用 `ZOO_LEDGER_CASES=on` 打开，和 `ZOO_LEDGER_EXPORT=on` 一起时导出并由 `-collect-outcomes` 合并到实验账本的 `cases/`。
  - **覆盖检查按"真的命中"算（2026-12-16，只在 `--verified-only` 下；不加时照旧按类别）**：以前只要现有规则里有同一个类别就整个跳过，结果是 AI 在现有规则没命中的事件上修好的类别永远学不了。现在每个来源案例在它自己的对象上（故障包，或 `--evidence symptom` 时记录的症状）过一遍现有规则：有规则下了同一结论的案例算已覆盖、从候选里拿掉（说明里列出规则）；其余照常（最少案例数照旧）；同类别的规则一个都没命中就不算覆盖；全部命中才算整个类别已覆盖。求不了值的规则算没命中。
- **第 4 步之四：影子判断对不对（`remedy knowledge stats`）**。结果里的每条影子记录（`outcome.shadow`）和**验证确认的原因**比，不和模型的答案比：结果是真修好、没被人标成错、不是共用、不是止血轨道时才算"判过"——类别相同（人改过的 `actual` 优先）、两边都有修法时修法也相同 → 判对，否则判错；其余算"未判"。每个条目列出判对 / 判错、连续判对（从新到旧，从进入影子起算）、最近 5 次判过里的判错数。影子条目的**策略会给的状态**：最近 5 次判错 ≥ 2 → `demoted`；连续判对 ≥ 3 → `active`；否则 `shadow`。正式条目照旧（失败 1 次 → `shadow`，最近 5 次失败 2 次 → `demoted`）。
  - **只是信息**，什么都不改。以后应用它的那一步：平台对数据仓库开一个**状态 PR**（改条目信封的 `status`、加一行 `history`，`why` 写统计依据和策略摘要，`pr` 写回 PR 号），在实验环境自动合并，在别的环境由人审；PR 合并后下一次加载生效。降级可以像今天的覆盖文件那样先在运行时生效、再补 PR；转正只经合并的 PR。
  - **应用（2026-12-16，`remedy knowledge apply`）**：`remedy knowledge apply (--ledger 仓库 | --dir 目录) [--repo 仓库] [--config | --rules] [--only 编号,…] [--pr] [--json]`。和 `stats` 同样计算，列出策略状态和当前状态不同的条目（`knowledge.Plan`）。**默认只打印计划**（含会改哪个文件）；加 `--pr` 才对数据仓库（`--repo`，默认 `--ledger`）每个条目开一个状态 PR，分支 `knowledge-status/<编号>-v<版本>-<新状态>`：改信封的 `status`、加一行 `history`（`why` = 统计依据 + 策略摘要，`pr` = 分支名），正文逐行保留；PR 说明列出统计。**命令永不合并**：实验环境由运行器或人合并，合并后下一次加载生效。跳过并写明原因：非规则种类、数据仓库 `rules/` 里没有文件的条目（产品自带的，用覆盖文件调低）、文件里的版本或状态和统计不一致、同一变化的状态 PR 已经开着。
  - **验证**：4d1033f（#197、#198 合并后）写的语料，开关关着重放 7 个变体共 296 次处理 0 差异；内核 4193 → 4196 行（只有 `shared_from`）。
- **休眠与唤醒（2026-12-17，开关 `knowledge_policy.dormant`，默认关，登记未验证到 2027-01-31；契约 1.9）**。温室实验的结构性结论：降级的条目不要删，留着并定期复查；降级要有替补，只删不换会退回"什么都没有"。**已降级就是休眠**：文件留着，运行时照旧不求值（不加第四种状态，运行时代码不改），开关只加下面两件离线的事：
  ```yaml
  knowledge_policy: {version: remedy.knowledge-policy/v1, dormant: {recent: 200, min_right: 1}}   # 括号里是默认值
  ```
  - **降级要写替补**：`remedy knowledge apply` 对每个改成 `demoted` 的条目选一个替补写进计划、`why` 和信封历史的新字段 `replacement`（契约 1.9，`KnowledgeTransition.Replacement`）：同一家族、正式或影子、不是这次也要降级的、不是相近故障清单；正式优先，再按真修好次数、影子判对次数、编号；没有就写 `none`。覆盖文件里 `status: demoted` 的行必须写 `replacement: <编号> | none`（编号要在条目集里、同一家族、不是已降级的），否则加载配置失败；开关关着时不要求。
  - **定期复查**：`remedy knowledge retest (--ledger 仓库 | --dir 目录) [--repo 仓库] [--config | --rules] [--recent N] [--pr] [--json]`（`internal/knowledge/dormant.go`）。取数据仓库里最近 `recent` 个**有已验证答案**的案例（每个事件取最新的结果；答案同胸腺筛选 `TruthOf`：验证确认的原因或人的标注；止血轨道、共用诊断的不算），标出**现行路径失败**的：结果不是"规则下了正确结论"，并且现行的正式规则在案例上重放也给不出正确答案（重放不了算给不出）。每条休眠的规则单独在这些案例上重放：在现行路径失败的案例上给出正确答案 = 判对；给出和正确答案不同的结论 = 误报（任何案例都算）。判对 ≥ `min_right` 且误报 ≤ 筛选的 `max_false_fires` → **唤醒为影子**（永远不直接变正式：转正照旧要连续判对和合并的状态 PR）。默认只打印；`--pr` 对数据仓库 `rules/` 里的条目开状态 PR（`demoted → shadow`，历史写复查依据），命令永不合并；产品自带、靠覆盖文件降级的条目写明"删掉覆盖文件里那一行来唤醒"。用配置时开关必须开着，否则拒绝；`--rules`（不读配置）用默认值。"定期"由运维方的计划任务跑这个命令（不在服务进程里）。
  - **验证**：a09ae6d 的 main 写的语料（7 个变体共 294 次处理）重放 0 差异（这些都是离线命令和加载检查，运行时不读）；内核不变。新测试：`TestRetestWakes`（现行规则漏掉、休眠规则判对 → 唤醒；有误报 / 判对不够 / 规则本来判对的案例都不唤醒）、`TestReplacement`、`TestCheckReplacements`、`TestKnowledgeDormantOverrides`、`TestKnowledgeRetestWakes`（打印 → `--pr` 开状态 PR，main 不变）、`TestKnowledgeRetestNeedsSwitch`。

## 8. 错误记录（M3，属于 api-factory 侧）

只对计算类 API：逻辑是纯函数 `Logic(req, rows)`，记录 `(req, rows)` 就能完整重放。

- **触发**：panic / internal 错误；输出违反设计书可推出的约束（比率越界、NaN、枚举外的值）；带调试头的请求（用于「用户说结果不对」）。
- **内容**：只含设计书引用的列；设计书标 `敏感` 的列替换成一致的假值；数量上限、保留期限。
- **存放**：在运行环境内（本地目录 / 对象存储，由环境插件决定）；PR 里只出现脱敏后的例子。
- **限界**：「没报错但结果错了」只能靠输出约束和用户反馈发现，不可能全部自动。

---

## 9. 安全与数据最小化

- 对被观察系统只读；查询走只读凭据；查询有超时和代价上限。
- **日志和追踪内容是不可信输入**（可能含攻击者写入的文本）。对策：AI 没有写工具；输出必须是结构化的 `diagnosis/v1`；结论只有在证据被平台复核后才生效；PR 永远需要人合并。
- **「人审」本身不是安全边界**（用户此前 AI-SRE-Platform 的实测：加人工审批后，Agent 直接执行破坏操作 2/2 → 0/2，但「建议人类去做同一件事」0/2 → 2/2。危害转移了，没有消失）。所以不能指望审查人挡住被注入诱导的 PR，对策放在 PR 生成之前：
  - 修法只能是修复插件声明过的**结构化操作**（`set 同时抢`、`set-load`、`append-example`…），模型不能提交任意 diff；
  - 每种操作有取值范围（例如 `负载` 的数字必须来自复核过的证据，不接受模型给的数字）；
  - 日志进入模型前先做注入标记 / 剥离，注入样本作为回归测试。
- **防御还有效吗，要能测**：定期把已知注入样本和已知症状案例喂给诊断（canary），检出率和误报率成对看；只看一侧的指标会骗人（同一项目的教训：一个完全失效的净化器，QPS / 延迟 / 错误率全是绿的）。
- 证据只放聚合值（比例、分位数、计数），不放键和原始记录。
- 平台自身的密钥只放在运行环境；产品仓库里没有任何使用方的地址、凭据、规则实例。
- **模型和数据的去向**：诊断模型看得到告警标签和查询结果。**不能离开环境的数据永远不发给云端模型**；云端模型（claude CLI 等）只用于数据允许外发的环境。升级模型（§4.2）不是本地的时候，配置必须显式写 `ai.escalate.cloud_ok: true`，否则拒绝启动。

---

## 10. 运行代价

| 部分 | 代价 |
|---|---|
| 规则诊断、效果确认 | 只读查询，几乎为零 |
| AI 诊断 | 只在规则未命中时；每天预算上限；同一症状指纹缓存结果 |
| PR 说明 | 较便宜的模型；可关闭 |

单次 AI 诊断的成本**未实测**，M2 用评测集测出来后再定预算。2026-12-02 起每次调用的 tokens / 美元 / 秒数都记在 `diagnosis.cost` / `outcome.cost`，日上限按跨进程的记录执行（§5「费用」）。

---

## 11. 路线图

| 里程碑 | 内容 | 验收标准 |
|---|---|---|
| **M0** | 契约（symptom / diagnosis / proposal / outcome / case / rule）+ 规则引擎 + 离线案例测试 | 6 条初始规则各有命中 / 不命中案例，离线测试全绿 |
| **M1** | Alertmanager / Prometheus 来源 + factory-manifest 上下文 + api-factory 修复插件 + 效果确认 | 在 lab 集群的 storefront-v2 上重现场景 A：施加热点负载 → 自动开 PR → 人合并 → 效果确认 `resolved`。环境：lab 集群里单独的 `remedy-lab` 命名空间（kubectl 直接建，不经 GitOps、不动其他命名空间）；修复对象是本地测试仓库（localgit），不往公开仓库开 PR；Alertmanager 的配置由 GitOps 管，M1 用「轮询 Prometheus 的 ALERTS」接收症状 |
| M2 | AI 诊断 + 证据复核 + 准确率记录 | 用 faultlab / SRE 评测集测出按类别的准确率；不达标的类别只出报告 |
| M3 | api-factory 错误记录（另提 PR）+ 场景 B | 注入一个计算错误 → 记录 → 重放 → 例子 PR（`待确认`）→ 人填值 → 修复 → 关闭 |
| M4 | 经验迁移（AI → 规则） | 至少一条规则由 AI 起草、人审通过 |
| M5 | gitops 修复插件（L1）、docs-platform / handover-platform 来源 | gitops 插件：kustomize（含 Rollout）/ Helm 三种布局各有一个只改一个环境的 PR，`kustomize build` 通过（§6.6） |
| 动物园 | 本机 k3d 上注入已知原因的故障，端到端打分（`e2e/zoo`） | 12 个场景 + 18 个留出场景每晚跑；回放（只重跑告警之后的部分）在改动后几十分钟内给出反馈（§11.1） |

### 11.1 故障动物园、回放、每晚运行（2026-12-01 / 02）

- **动物园**（`e2e/zoo`，README）：k3d `remedy-zoo` 上的 storefront + kube-prometheus + Chaos Mesh，场景 = 注入 → remedy 每轮 `once` → runner 扮演审查人和 Argo CD（合并、apply）→ 按标准答案打分、在 zoo 自己的经验库里标注。`lab: true` + `gate.lab_bypass` 让 L0–L2 的 AI 结论不用样本就能走到 PR（只限实验环境，每次放行都 WARN，L3 / L4 照旧只出报告）；`verify.hold / within` 的整体缩短也只在 `lab: true` 时允许；这两项还要求 `data_class: synthetic`（缺省 production、personal 都在加载时拒绝，2026-12-15）。两个 lane（`storefront-zoo` / `storefront-zoob`，各自的 overlay、base、remedy 和状态库）可以同时跑两个场景；影响整个节点的场景（CPU 压力、流量高峰）`exclusive`，单独跑。
- **确认器的自检**（`zoo-runner -verify-sanity <运行目录> -tsdb <id>`，2026-12-03）：确认器自己也会错（只看症状时，一个 CPU 修法在内存崩溃循环继续的时候被判成修好）。对一次 live 运行的每个上线了的根因修法，在这次运行的 TSDB 拷贝上算「resolved 需要的条件」（确认查询、触发告警已停、workload 健康）：**修法上线前一刻**（no-op：故障原样、什么都没改；不早于事件建立——再早告警可能还是 pending，那时「成立」什么也说明不了）必须**不成立**，**确认器判 resolved 的时刻**必须成立；写 `<运行目录>/verify-sanity.md`。12-03 白天已知场景（qwen）5/5、12-03 夜 live（qwen 7 个场景 5 个上线修法、gemma4:12b 4 个上线修法）都是 no-op 不成立、修好时成立，合计 14/14；其中 memory-limit-too-low 的 CPU 修法那一条，no-op 时确认查询（CFS 限流 < 25%）**已经成立**，只靠 workload 健康（重启、KubePodCrashLooping）才不成立——只看症状的确认器分不出「修了」和「没修」。
- **回放**（`zoo.sh replay`，`e2e/zoo/runner/replay.go`）：检测每次都是 10/10，慢的是告警之后。fixture（`zoo-replay/v1`，每个场景一个）= 第一波事件经过上下文之后的症状、live 诊断的时刻、复核过的查询结果、场景提交时 gitops 仓库的 `storefront/` 和渲染结果、一份 **Prometheus TSDB 的拷贝**的 id。回放时本机 docker 起一个 Prometheus 读这份拷贝，前面放一个代理：没带时间的查询（规则）钉在 live 的评估时刻，AI 的查询带评估时刻（§4.2「证据的时刻」；2026-12-03 之前是症状开始的时刻）——所以模型问什么都有真实的答案。每个事件在全新的状态库 / gitops 仓库 / 经验库里跑 `remedy once --symptom`（和 live 同一个二进制），再跑最多两轮。**测不了**：合并之后的事（上线、确认、重新诊断）、告警的时机、事件之间的去重。live 运行结束时自动拷 TSDB（`<work>/replay/tsdb/<id>`，留最近 7 份）、生成 fixture（`<run>/fixtures/`）。
- **定期评测**（`e2e/zoo/nightly.sh`，LaunchAgent `local.remedy-zoo-nightly`；2026-12-03 起不再固定 01:45：每 30 分钟检查，动物园锁空着并且 main 有没评测过的提交或上次评测超过 24h 才开始；改动集群的 `zoo.sh` 命令都拿同一把锁 `$W/zoo.lock`，人、agent、评测不会互相撞；每次运行写 `run.json`（模型、提交、起止时刻）；e2e/zoo/README「定期评测」）：main 的 12 场景 3 轮 + 留出集 1 轮 + 回归集合的回放 1 次（顺序 run-1 → 回归回放 → heldout → run-2 → run-3），两个 lane，默认只用 qwen；结果、稳定性表、回归集合（live 没完全对的场景会加进去，§6.10）和回归回放的结果提交到数据仓库（本地）。
- **回归 fixture 与横向扫描**（2026-12-02）：见 §6.10、§6.9。横向扫描的验证题在 `scenarios/scan/`（`ZOO_SET=scan`，不进每晚）。

---

## 12. 与业界做法的关系和差距

以下是我对这几类工具的理解，没有逐一核实最新版本。

| 业界的做法 | 例子 | 本平台的不同 / 差距 |
|---|---|---|
| 告警增强 + runbook 自动化 | Robusta、StackStorm、Rundeck 类 | 它们多数执行操作（重启、扩容），修在 L1。本平台只开 PR，重点在 L2（规格），并要求效果确认；止血（回滚、扩容）也是 PR，确认是 `mitigated` 而不是「修好」（§6.7） |
| AI 诊断 K8s / 告警 | k8sgpt、各家 「AI SRE」产品 | 它们的诊断多停在报告。本平台要求证据可复核，并把经验迁移成规则 |
| 事故管理 | PagerDuty、incident.io、Rootly | **不做**：值班、通知升级、事故沟通不在范围内 |
| 服务拓扑 / 因果图 | 大型 APM 厂商；研究里的 MicroRCA 等 | v0.1 没有，跨服务的原因只能靠 AI 调查。2026-12-14 起有从仓库得到的依赖图和一致性定位（§6.25，默认关）：只在唯一时下结论、只出报告，没有调用指标的因果图 |
| 大规模评测 | 大公司用成千上万的历史事故 | 评测集小（个人规模），准确率的置信区间宽 |

**有意识的取舍**：不做自动修复执行、不自动合并。代价是 MTTR 比「自动扩容」类工具长；换来的是修在对的层、可审查、经验可积累。

---

## 13. 未决问题 ⚖️

已决定（2026-11-30）：

| # | 问题 | 决定 |
|---|---|---|
| 1 | 名字 | `remedy-platform`（暂定名直接用） |
| 2 | 语言 | Go |
| 3 | 状态存储 | 进行中的状态 = SQLite；经验库 = 私有 Git 数据仓库（§7.2） |
| 4 | PR 粒度 | 一个修法一个 PR + 限流 |
| 5 | AI 直接开 PR 的门槛 | 按类别准确率 ≥ 90%（最近 30 个、样本 ≥ 20），跌破自动降级（§5） |

仍未决：

1. **M1 的 Prometheus**：草案为读 lab 集群 storefront-v2 的，只读。
2. **自动合并**：草案为**永远不**，即使是 `负载` 的数字。
3. ~~`domain-value-unknown` 怎么处理~~ → 2026-11-30 实现时决定：开 PR 加映射值，`含义` 列为 needs_human；如果是脏数据，审查人关闭 PR 并写理由，进入拒绝记忆。
