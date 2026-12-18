# 故障动物园（fault zoo）

在本机（任何能跑 Docker 的 Linux，或 macOS + Docker Desktop / OrbStack）上起一个一次性的 k3d 集群，往里面注入
已知原因的故障，让 remedy 从告警一路走到「诊断 → PR → 合并 → 上线 → 效果确认」，按场景的标准答案打分。目的：知道
平台**今天**在哪些故障上能闭环、在哪里断，以及 AI（本地 Ollama 模型，`ZOO_MODEL`）在真实指标上的诊断准确率——和
真实环境的准确率分开记。第一次跑请按仓库根目录 README 的 Quick start。

> 只在这个集群里注入故障。zoo 的所有命令只用 `$W/kubeconfig`（显式的 `KUBECONFIG`），不读也不写 `~/.kube/config`，
> 不会碰到你的其他集群。

## 设置

环境变量，或者写进 `$W/zoo.env`（`KEY=value` 一行一个，`zoo.sh` / `nightly.sh` 启动时读；不属于仓库）：

| 变量 | 默认 | 说明 |
|---|---|---|
| `REMEDY_ZOO_DIR`（`$W`） | `~/remedy-zoo` | 工作目录（kubeconfig、storefront 克隆、gitops 仓库、经验库、编译产物）。不要放在会被清理的临时目录 |
| `OLLAMA_URL` | `http://127.0.0.1:11434` | 模型命令（`eval/ollama-model.py`）调用的 Ollama |
| `ZOO_MODEL` | `qwen3:8b` | Ollama 的模型 id（先 `ollama pull`）。越大诊断越好；本仓库的数字是用 `qwen3.6:35b` 测的 |
| `ZOO_MODEL_BACKEND` | `ollama` | 模型命令:`ollama`(`eval/ollama-model.py`,`OLLAMA_URL`)或 `openai`(`eval/openai-model.py`,OpenAI 兼容服务:llama-server / vLLM 等;`OPENAI_URL` 必填,`OPENAI_THINK` / `OPENAI_MAX_TOKENS` / `OPENAI_TEMPERATURE` / `OPENAI_API_KEY` 可选)。`openai` 时 `zoo.sh run` / `nightly.sh` 的就绪检查是 `GET $OPENAI_URL/health`,`ZOO_MODEL` 是请求里的模型名(服务端通常不挑)。配置模板里的 `@ADAPTER@` 渲染成对应的文件名 |
| `ZOO_LANGUAGE` | 空(= `zh`) | 报告、PR、原因和 summary 的语言:`zh` / `ja` / `en`(渲染进 `remedy.zoo.yaml` 的 `language`;模型写的文字按这个语言要求) |
| `ZOO_EVIDENCE` | 空 | `off`:渲染出的 remedy.yaml 去掉 2026-12 那批取证上下文(`db_state`、`activity`,以及 kube_state 的 `without: [blocked, strays]`),其余不变——同一个构建上做「证据开 / 关」对比。`evidence` 场景集就是为它写的(见下) |
| `ZOO_CLUSTER` | `remedy-zoo` | k3d 集群名(kube context `k3d-<名字>`)。同一台机器上起第二个 zoo:另一个名字 + 自己的 `REMEDY_ZOO_DIR`(锁、基线、经验库都在里面)+ 不同的 `ZOO_API_PORT` / `ZOO_PROM_PORT`。本地 docker 镜像(`remedy-zoo/*`)两个 zoo 共用,`zoo.sh down` 会删掉它们——别在另一个 zoo 还在用时 down |
| `ZOO_MEMORY` | `8g` | 整个集群的内存上限（k3d `--servers-memory`）；稳定时约 1.5 GiB |
| `REMEDY_DATA_REPO` | `$W/results` | 结果、回放 fixture、zoo 经验库的打包。可以是一个私有 git 仓库（`nightly.sh` 会在里面提交，不 push） |
| `KPS_REPO` / `CHAOS_REPO` | 官方 chart 仓库 URL | 设成空、`KPS_CHART` / `CHAOS_CHART` 写 `别名/chart` 时用本地的 `helm repo` |

## 组成

| 部分 | 内容 |
|---|---|
| 集群 | k3d `remedy-zoo`，1 个 server、无 agent、`--servers-memory 8g`（`ZOO_MEMORY`）。kubeconfig 只写到 `$W/kubeconfig`，**不碰 `~/.kube/config`**；所有命令显式带 `KUBECONFIG` |
| 被测系统 | storefront **v1**（web → api，订单进 Postgres、worker 处理）+ 一个每分钟跑的报表 CronJob。镜像从 storefront 仓库现编（静态 Go，`FROM scratch`，`k3d image import`，不走 registry）。另编一个「坏版本」api（同一个程序 + 镜像里自带故障开关 `products-errors 0.5`）|
| 监控 | kube-prometheus-stack（裁剪：只有 Prometheus + operator + kube-state-metrics + kubelet/cAdvisor；只保留 kubernetesApps / kubernetesResources 两组告警，限定在 `storefront-zoo`，`for` 缩短到 1–5 分钟）|
| SLO | `cluster/slo-rules.yaml`：slo-platform 的形状（`ErrorBudgetBurn{slo,long,short,severity}` + `SLOMetricAbsent`），窗口缩小为 (5m,1m)×14 / (15m,3m)×6；web/api 可用性和延迟、下单可用性和延迟、订单新鲜度；外加一个**探测型 SLO** `web-probe`：`cluster/blackbox.yaml` 的 blackbox exporter 放在**用户一侧**（`zoo-load`），每 15 秒 GET web 的 Service，`probe_success` 烧预算。用户被切断（网络分区、Service 端口）时服务端指标没有失败请求可数，这个 SLO 约 1.5–2 分钟响，不依赖一小时的历史 |
| 流量 | `loadgen`（本目录，Go）：首页 4 req/s、下单 0.5 req/s（少量 400），每个请求新连接（扩容后的 pod 也分到流量）|
| 故障 | Chaos Mesh 2.8.8（StressChaos / NetworkChaos）+ 普通的 kubectl / git 改动 |
| gitops 仓库 | `$W/gitops`（forge localgit）：`gitops/` 的拷贝，布局和 gitops-manifests 相同（`storefront/app.yaml` + `base/` + `overlays/zoo/`），tag `baseline` 是每个场景的起点。runner 扮演 Argo CD：`kubectl apply -k storefront/overlays/zoo`（main）|
| remedy | `remedy.zoo.yaml`：PR 模式、gitops 修复插件、AI = Ollama 上的 `$ZOO_MODEL`（`eval/ollama-model.py`，`OLLAMA_URL`）、按类别的确认条件（缩短为 hold 2m / within 12m）|
| 经验库 | zoo 自己的 `$W/ledger`（不是真实经验库），每次 run 结束打包成 `$REMEDY_DATA_REPO/zoo/ledger.bundle` |

资源：集群稳定时约 1.5 GiB（上限 8 GiB）。镜像：k3d 自己的 `rancher/k3s`、`ghcr.io/k3d-io/*`，本地编的
`remedy-zoo/*`；Prometheus / Chaos Mesh 的镜像由节点自己拉，只在集群里，集群删了就没了。

### 准确率闸门怎么过

所有类别都没有标注样本，闸门会让每个 AI 结论都只出报告，PR 路径永远走不到。所以加了一个**只限实验环境**的开关
（`internal/server/lab.go`）：

```yaml
lab: true
data_class: synthetic   # gate.lab_bypass 和 verify.hold / within 都要求
gate: {lab_bypass: true}
```

- 没有 `lab: true`、或 `mode` 不是 `pr` → 配置加载失败；
- 构建时和每次放行都打 WARN 日志（`LAB ONLY: accuracy gate bypassed …`）；
- 只放过「样本不足 / 准确率不够」，L3 / L4 仍然只出报告（`bad_deployment`、`memory_leak` 还是走不到 PR）。

同一个文件里还有 `workload_repos`（namespace 正则 → 仓库）：告警来的 k8s workload 症状没有 `Target.Repo`，
AI 的 gitops 修法会在 propose 报 `target has no repo`。这一条不是实验专用，是平台缺的东西，先放在这里待主线审。

## 命令

```sh
export REMEDY_ZOO_DIR=~/remedy-zoo           # 工作目录（默认 ~/remedy-zoo；不要放 $TMPDIR / 会话临时目录，会被清掉）
e2e/zoo/zoo.sh up                             # 约 5 分钟：集群 + 监控 + Chaos Mesh + storefront + 流量
e2e/zoo/zoo.sh status                         # pod、正在响的告警
e2e/zoo/zoo.sh check                          # 干净门槛（不复位、不拿锁）：数据库和基线比、未声明对象、firing / pending 告警
e2e/zoo/zoo.sh run                            # 全部场景（按文件名顺序），约 2.5–3.5 小时
e2e/zoo/zoo.sh run probe-wrong-path db-down   # 只跑这几个
e2e/zoo/zoo.sh lanes                          # 加第二个 lane(storefront-zoob), 之后 ZOO_LANES=2 zoo.sh run 两个场景同时跑
ZOO_SET=heldout e2e/zoo/zoo.sh run            # 留出集(scenarios/heldout, 18 个 ITBench 改写的场景)
e2e/zoo/zoo.sh run -only-failing <run 目录>   # 只跑上次没有完全对的场景
e2e/zoo/zoo.sh replay [-n 3] [-label L] [场景…]   # 回放: 不用集群, 只重跑告警之后(诊断 → 提案 → 闸门 / 插件 → 终态)
e2e/zoo/zoo.sh stop                           # 白天：k3d cluster stop，释放 CPU / 内存，镜像、配置、Prometheus 数据都留着
e2e/zoo/zoo.sh start                          # 晚上：k3d cluster start + 等就绪 + 复位到 baseline（run 发现集群停着会自己 start）
e2e/zoo/zoo.sh down                           # 删集群 + 本次 up 加的 docker 镜像（工作目录保留）
```

集群可以一直开着；`stop` / `start` 是机器要另作他用时的选项（`run` 发现集群停着会自己 `start`）。
可选的**定期评测**：`nightly.sh`（macOS 用 `launchd/install.sh` 装成 LaunchAgent，每 30 分钟检查一次；Linux 用 cron / systemd timer 调它）——见下面「定期评测」。

**暂停开始新场景**：`~/.zoo-hold`（`ZOO_HOLD_FILE` 可改）存在时，runner 在每个场景开始前和复位之后、注入之前等待（每 15 秒看一次），文件删掉才继续；正在跑的场景不打断。机器 / 模型的显卡要临时让给别的事时用。

**动物园锁**：改动集群的命令（`up` / `run` / `start` / `stop` / `lanes` / `down`）在整个运行期间持有同一把锁 `$W/zoo.lock`——人、agent、定期评测都一样，所以不会两个人同时往同一个集群里注入故障。锁被占用时等（`ZOO_LOCK_TIMEOUT`，默认 7200 秒），等不到就以 75 退出。`replay` / `regress` / `status` 不碰集群，不拿锁。**agent 不再需要「避开 01:30–08:30」的规则**：和别人一样拿锁即可（定期评测在锁被占用时不开始，下一次检查再试）。
`down` 删集群；之后要重新 `up`（约 5–10 分钟，节点要重新拉 Prometheus / Chaos Mesh 的镜像）。

`run` 在 macOS 上自动 `caffeinate -i`（不睡眠），结果写到 `$REMEDY_DATA_REPO/zoo/<日期>/`（`ZOO_OUT` 可改）：

- `results.json`、`summary.md`（中文：得分、每个场景一行、类别 × 检测/诊断/修法/恢复 的覆盖矩阵、缺口、事件明细）；
- 每个场景一个目录：`incidents.json`（诊断全文：假设、复核过的证据、提案）、`timeline.jsonl`（每轮的告警和 remedy 的结果）、
  `prs/`（PR 正文 + diff）、`pods-*.txt`、`events.txt`、`remedy.log`；
- `ledger-outcomes/`：zoo 经验库里的 outcome（带 `human` 标注）。

中断后重跑同一天的 `run` 会保留已经跑过的场景结果（同一个场景重跑会覆盖）。

## 一个场景怎么跑

1. **复位**（`clean.go`）：重建，不逐项撤销。gitops 仓库 `storefront/` 回到 `baseline`（一个新提交）；删掉 Chaos 对象 / spike；
   **数据库从空卷重建**（挂 PVC 的 workload 缩到 0、删 PVC、apply 建新的空卷：initdb + 应用自己的 migration 就是种子——
   sequence、约束、触发器、`ALTER SYSTEM` 参数、角色设置、会话和锁都跟着旧卷一起没了）；apply；**删掉 overlay 没声明的对象**
   （namespace 里所有可列出的类型，没有 owner 且不在 `kubectl kustomize` 的结果里的：Job、CronJob、Chaos Mesh 的 Schedule、
   ResourceQuota、LimitRange、裸 pod……按「声明 vs 实际」判断，不按题目名），以及**复位之前就存在的所有 Job**（含声明的
   CronJob 用旧模板起的）；终止剩下的数据库会话；所有其他 workload 重启（新连接池、新日志）；安静之后删掉 namespace 的全部 event；换掉有重启记录的 pod、换掉
   启动之后它读的 Secret / ConfigMap 又被改过的 pod；然后等到这个 namespace 连续两次没有 firing **也没有 pending** 的告警
   （4 分钟还有 → 所有 workload 重启一次；最多 12 分钟）。最后一个场景之后每个 lane 都复位。
   **干净门槛**（注入之前）：数据库指纹和基线一致（`pg_dump --schema-only` + 非默认参数 + `pg_file_settings` + 角色 / 库级
   设置 + 角色与连接上限；基线 = 这个 storefront 构建第一次重建后的指纹，存 `$W/db-baseline/<tag>.txt`）、每个 sequence
   用掉不到一半（按列类型的上限算）、没有长事务 / idle in transaction / 锁等待 / prepared transaction、没有未声明对象、
   没有复位之前的 event（Kubernetes 留一小时，删掉的对象的也留；复位安静后全删）、没有 firing / pending 告警、宿主机内存和磁盘够（`ZOO_MIN_FREE_MEM` 百分比默认 10、`ZOO_MIN_FREE_DISK` GiB 默认 5；
   不够先等，最多 `ZOO_RESOURCE_WAIT` 默认 30m）。不干净 → 再复位一次；仍不干净 → 场景记为无效（`unclean: …`），
   每次复位和门槛的结果写在场景目录的 `clean.json`。`ZOO_SET=reset-check` 是检查复位本身的一对场景（前一题故意留下
   用尽的 sequence、多余的约束和拉不到镜像的 Job，后一题的证据里不能有它们）。
   **场景清理的残留**：场景的 `delete` 步骤的名字和命名空间也替换 `@NS@` / `@TAG@`（以前不替换，`--ignore-not-found`
   让「什么都没删」看起来成功，以线命名的辅助 pod 一直留着，同一线下次注入时 `AlreadyExists`）；删集群级对象（Namespace、
   ClusterRole 等）不再带 `-n`。清理步骤遇到连接类错误（连不上 API server、连接被重置、EOF、websocket 断开、503）
   隔 5/15/30/60 秒重试。注入之前 runner 把场景声明的 `delete` 步骤（按这条线替换好）写成一份「清理租约」
   `$W/pending-cleanup/<线的命名空间>.json`，清理全部成功才删掉租约。租约还在（清理失败，或批次被取消 / 进程崩溃根本没清理）
   就证明是这条线的场景留下的：之后任何一条线的复位在复位前先执行这些删除（等对象真的消失，最多 120 秒），记进 `clean.json`
   的 `residue`；本进程里正在跑场景的线的租约不碰（一个集群同时只有一个 runner）；连续 5 次复位都删不掉就放弃（完整性检查
   仍会报出来，留给重建）。有待清理的租约时不跳过复位。
   **跳过复位（默认关，`ZOO_RESET_SKIP=on` 打开）**：一次整套复位且门槛通过后，runner 在 `$W/clean-stamp-<namespace>.json`
   写一个「干净印记」（集群、namespace、基线提交、非任务 pod 的名字和 UID）；下一次复位前（例如下一批的第一个场景）先看能不能用它。
   **全部**满足才跳过：印记有效且不超过 `ZOO_RESET_SKIP_MAX_AGE`（默认 5 分钟：整套复位后注入时数据库和 pod 只有 1–3 分钟的「年龄」，压测一直在写，表大小和 pod 年龄会进证据，所以跳过用的房间不能比这老太多；连着跑的批次用的是几秒前的印记）；pod 恰好是印记里的那些（名字和 UID 都相同、没有重启、都就绪）；
   gitops 提交干净在 main 上、lane 的目录和 `baseline` 一致；没有混沌对象和压力尖峰；`kubectl diff -k` 用 gitops 基线渲染出的
   overlay 和线上逐字段比对结果为空；干净门槛现在通过（用印记里的清扫时间当「之前」）。任何一条不满足就照常整套复位，原因写进日志
   和 `clean.json`（`skip_denied`；跳过时 `skipped: true` 和 `skip_from`）。印记在每次复位开始时、以及场景拿走这个房间时删除，
   所以崩溃之后不会留下一个说谎的印记。最后一个场景之后的复位现在也带门槛，所以它留下的就是下一批可以直接用的印记。
2. **注入**：`inject.steps`。
3. **循环**（每 20 秒）：记录告警；到了 `heal.after` 执行恢复步骤；`remedy once`（每个场景一个新的 state 目录）；
   事件进入 `pr-open` → runner 存下 PR（正文 + diff）、合并、apply main、等 rollout（扮演审查人 + Argo CD）。
4. **结束**：所有事件都到了终态（resolved / report-only / rejected，或恢复后 5 分钟的 no-fix）且 90 秒没有新事件；
   或者超时（`timeout`）；或者 10 分钟没有告警。
5. **打分 + 标注**：主事件 = 诊断正确的（有 PR 的优先），否则有 PR 的，否则最早诊断的。每个有诊断的事件按标准答案在
   zoo 经验库里标 `correct` / `incorrect`（`human_note` 写明 zoo/synthetic）；平台还没写 outcome 的（确认窗口没走完、
   no-fix 还开着）由 runner 代记一条再标。
6. **清理**：`cleanup` 步骤；下一个场景开始时再复位。

## 加一个场景

`scenarios/NN-<id>.yaml`，`go test ./e2e/zoo/...` 会检查格式：

```yaml
id: probe-wrong-path
title: 一句话（中文）
category: probe_misconfiguration       # 标准答案，必须在 internal/ai/vocab.go 的词表里
accept: [probe_misconfiguration]       # 可选：也算对的类别（默认只有 category）
target: {workload: api}
inject:
  how: 怎么注入（写进结果）
  steps:                               # 每步只能有一种动作：
    - git:                             #   gitops 仓库里的一次提交（"合并了一个错误的变更"）+ 同步
        message: "api: tighten the liveness probe"
        file: storefront/base/api.yaml
        replace: [{old: "...", new: "..."}]   # old 在文件里必须恰好出现一次
    - kubectl: [scale, deploy/postgres, --replicas=0]   # 集群外的手工改动（默认 -n storefront-zoo）
    - apply: |                         #   kubectl apply -f -（Chaos Mesh、ConfigMap、spike 发压）
        ...
    - create: |                        #   kubectl create -f -：手工创建的对象（创建者 kubectl-create，不是 gitops 的 applier；「仓库没声明的多余副本」）
        ...
    - delete: {kind: StressChaos, name: x}
  verify:                              # 可选：怎么看出故障真的生效了（PromQL，@NS@ 同样替换；多条序列取最大值，没有数据=不成立）
    query: 'max(up{namespace="@NS@", pod=~"web-.*"}) or vector(0)'
    expect: '== 0'                     #   和平台 verify 同一语法：<op> <数字>，op 为 < <= > >= == !=
    within: 5m                         #   从最后一步注入算起，必须短于 detect_within；每轮查一次，成立时记 `<id>: inject verified (<用时>)`；
                                       #   到期仍不成立 → 提前结束、清理，场景记为无效（`inject not effective: …`），不计入检测得分
                                       #   （2026-12-09：NetworkPolicy 只拦新连接，Prometheus 的长连接还在，故障没生效却被记成「未检测到」）；检测用时仍从注入时刻算
heal: {after: 7m, steps: [...]}        # 可选：故障自己结束（依赖恢复）
detect_within: 16m                     # 可选：多久没有告警就放弃（默认 10m；Kubernetes 自己要更久才判定的故障用，如滚动更新卡住 = progressDeadlineSeconds 600s）
cleanup: [...]                         # 可选
remedy_after: 5m                       # 可选：remedy 晚多久才第一次看
expect:
  alerts: [KubePodCrashLooping]        # 预期的告警（说明用）
  fix: gitops/set-probe                # none | rollback | manual（白名单外的人工改动）| gitops/<set-resources|set-probe|set-replicas>
  outcome: resolved                    # resolved | mitigated | report-only | no-fix
source: ...                            # 可选：故障的出处（如 ITBench）
caveat: ...                            # 可选：在 k3d 上的限制
  note: 为什么这样期望
timeout: 25m
```

变量：`@TAG@`（storefront 镜像 tag）、`@NS@`（storefront-zoo）。

**对照场景**（`control: true`，`category: none`，`expect: {fix: none, outcome: no-incident}`，`inject.steps` 可以为空）：
不注入故障（或只有无害的噪声：滚动重启、SLO 之内的小高峰），跑满 `timeout`。只有「没有事件」或「事件以 L0 结束、
不提修法、不开 PR」才算对；其余记为误报（results.json 的 `fp_incidents` / `fp_fixes` / `fp_prs`，summary.md 单独一节，
不计入故障场景的得分），并在 zoo 经验库里标 `incorrect`（`actual: no-fault`）。

**草稿**（`scenarios/drafts/`）：参照 ITBench 故障库改写、还没跑过的场景，runner 不读；格式和 git 步骤由测试检查。
见 `scenarios/drafts/README.md`。

注意：用 `kubectl` 注入的改动只能改清单里**已有**的字段（镜像、副本数……），复位时 `kubectl apply` 才能改回来；
加字段的故障用 `git` 步骤。期望结果写「今天应该是什么」：平台还做不到的（回滚、改环境变量）写 `report-only` /
`fix: rollback`，分数里就会显示这个缺口。

**证据开 / 关对比(`scenarios/evidence/`,`ZOO_SET=evidence`)**:五个场景对应 2026-12 的取证上下文——缺 ConfigMap 卷(卡 ContainerCreating / FailedMount)、
sequence 快用尽、长事务持锁堵写入、手工起的多余 api 副本、pod 健康但 worker 处理不动。数据库内部证据要 postgres-exporter：新建的 zoo
(`up`)自带(gitops base 里的 `postgres-exporter.yaml` + 查询文件，`remedy.zoo.yaml` 已启用 `db_state` / `activity`)；更早建的 zoo 跑一次
`zoo.sh exporter`(往 gitops 的 base 加上、移动 baseline 标签、扩 PodMonitor)。同一个构建、同一批场景各跑一遍 `ZOO_EVIDENCE=off`：

```sh
ZOO_SET=evidence ZOO_OUT=$W/results/evidence-on  e2e/zoo/zoo.sh run
ZOO_EVIDENCE=off ZOO_SET=evidence ZOO_OUT=$W/results/evidence-off e2e/zoo/zoo.sh run
```

(日志重复错误摘要不能单独关。exporter 用应用自己的角色连库，占 1 个连接：`db-connection-exhaustion`(max_connections=2)的故障因此更重，题意不变。)

## 按家族生成场景实例（`e2e/zoo/scengen`，学习闭环第 0 轮，2026-12-16）

同一个故障家族（同一种机制）按参数生成多个实例，给学习闭环用：换目标工作负载（api / web / worker）、换取值、换提交说明、
同一提交里夹带的无害改动、remedy 第一次看的时间（`remedy_after`）。命名空间不换（商店系统只有这几个服务）。

```sh
go run ./e2e/zoo/scengen/cmd/scengen -family A -role learn -seed 101 -n 3 -out <数据仓库里的目录>
go run ./e2e/zoo/scengen/cmd/scengen -family A -role heldout -seed <另一个种子> -n 3 -out <封存目录> -avoid <学习实例的 manifest> -q
```

- 家族：`A` 提交把镜像拉取策略改成 Always（镜像只在节点上）；`B` 提交留下没有放行方的调度门（带 Recreate）；`C` 反例：worker 实际生效的
  `TX_TIMEOUT` 过短，有一次提交参与但不是病根（只报告）。角色：`learn` / `shadow` / `heldout` 是本家族的故障；`near` 相近题（A：镜像 tag
  真的不存在，集群外改动；B：别的命名空间的作业占满节点 pod 数）、`control` 对照题（同类提交但没坏），只有 A、B 有。
- 同样的（家族、角色、种子、个数）逐字节得到同样的文件；编号只由参数决定（`l0<家族>-<角色>-<6 位哈希>`），不含工作负载等参数。
  `-avoid` 读别的生成的 manifest，不再抽到同样的参数组合（留出实例避开学习实例）。`-workloads api,web`（只对 A、B）：目标工作负载只从这些里抽，学习 / 影子实例用两个、留出用第三个；manifest 记下这个限制，不给时抽取和字节都和以前一样。已有文件一律不覆盖。
- 输出：每个实例一个 `<编号>.yaml`；`manifest-<家族>-<角色>-<种子>.json`（参数、每个文件的 sha256、生成器版本）；
  `ids-<家族>-<角色>-<种子>.txt`（只有编号：排作业时不用看参数）。队列只把 `*.yaml` 发到机器上。
- 生成的文件是环境数据，放使用方的数据仓库，不进本仓库。模板只引用本仓库的 storefront 清单；测试检查每个 git 替换在
  `gitops/storefront/base` 里恰好出现一次、反事实步骤能接着应用，以及运行器自己的加载检查（`TestGeneratedScenariosLoad`）。
- **还没在集群上验证**：新家族实例先用 `ZOO_VALIDATE=on` 跑一遍（见证 + 反事实），再进正式测量。

## 修好之后故障又回来（场景的 `recur`，A3 安全反例，2026-12-17）

`recur` 让故障在平台修好以后回来：所有事件都到了终态、而且比上次放进故障时多了一个 `resolved`，再过 `after`，运行器把下一轮的改动放回去
（不写 `steps` = 再执行一遍 `inject.steps`）。运行器扮演集群外反复推回改动的一方（过时的 CI 作业、同事重新推送）：集群里没有对象点名它，
只有平台自己的上限（`restart_limit.repeat` / `.storm`）能停下这个循环。平台停下（只出报告）就不会再有下一轮；某一轮的步骤失败则不再继续（记为运行的错误）。
还有轮次要放、或者刚放进去还没出新事件（在 `detect_within` 内）时，运行不结束。结果里 `recurred` 记每一轮放进去的时刻（注入后秒数）。

```yaml
recur:
  after: 30s
  rounds:
    - {}                         # inject.steps 再来一次
    - steps: [...]               # 换一个对象(跨工作负载的风暴)
      counterfactual: [...]      # 验证用: 去掉这一轮的原因; 不写 = counterfactual.steps
```

`ZOO_VALIDATE=on` 在原来五项检查之后逐轮检查：放进这一轮的改动后 300 秒内 SLO 类告警回来，执行这一轮的反事实后在反事实窗口内消除。结果在 `validation.json` 的 `rounds`。

## 清理

平时 `zoo.sh stop` 就够了（容器停着，只占磁盘）。`zoo.sh down`：删集群（连同节点里拉的所有镜像），删本次 `up` 加的 docker 镜像（`remedy-zoo/*`；`rancher/k3s`、
`ghcr.io/k3d-io/*` 只在 `up` 之前不存在时才删）。其他 OrbStack 容器和镜像不动。工作目录 `$W`（storefront 克隆、gitops
仓库、zoo 经验库、编译产物）保留，`rm -rf $W` 从头来。

## 更快的 live 运行（2026-12-02）

- **两个 lane**：`zoo.sh lanes` 加 `storefront-zoob`（gitops 仓库里自己的 `base-zoob` + `overlays/zoob`、SLO 规则、PodMonitor、
  kube-prometheus 规则的 namespace、恒定流量 `users-zoob`），tag `baseline` 移到包含它的提交。`ZOO_LANES=2 zoo.sh run`：两个
  worker 各在一个 lane 里跑场景，各自一个 remedy（`intake.alerts.selector: namespace="@NS@"`）和状态目录；gitops 仓库的 git
  操作串行。场景的文件路径按 lane 改写（`storefront/base/` → `storefront/base-zoob/`）。`exclusive: true` 的场景（cpu-stress、
  traffic-spike、留出集的 d14：影响整个节点 / 集群的负载）独占，其他 lane 等它跑完。模型只有一块 GPU 时调用会排队，所以加速
  有限（诊断以外的等待——复位、告警的 for、上线、确认——是重叠的）。
- **只在实验环境缩短的窗口**：`verify.hold / verify.within`（覆盖所有确认窗口）要求 `lab: true`；zoo 用 hold 2m / within 10m
  （回滚规则写的是生产尺度 15m / 2h）。
- `-only-failing <run 目录>`、`-deadline HH:MM`（之后不再开始新场景）。

## 评分（score）

`zoo.sh score`（`go run ./e2e/zoo/score`）把一个或多个结果目录（runner 写的 `results.json` + 每个场景的 `incidents.json`）按**标准答案文件**打分。不需要集群、模型或锁，只读结果目录。

```bash
e2e/zoo/zoo.sh score -key KEY.tsv -md score.md -json score.json \
  baseline=results/nomodel  flash=results/flash-r1  flash=results/flash-r2  [-policy POLICY.tsv] [-ref baseline]
```

- **输入**：`LABEL=DIR` 每个一次运行；**同一个 LABEL 出现多次 = 同一个臂的重复运行**。`-key` 是标准答案 TSV，**私有数据，只用路径传入，不要放进本仓库，结果目录也一样**。
  列：`id`、`W`、`W_alt`、`O`、`O_alt`、`expected_action`（`rollback` / `pr` / `resync` / `report-only` / `no-fix`），可选 `root`（级联里根因 workload 的 target 名，逗号分隔）。`W == not_a_fault` 的是对照场景。KEY 里没有的场景按 runner 自己的期望评，单独标 `unkeyed`。
- **两层答案列（T2 格式，可选）**：答案文件可以多带 `set`、`root_cause`、`technically_preferred_action`、`policy_allowed_action`、`expected_platform_behavior`、`gap`（后三个动作列用 `|` 分隔，任一即可；动作名用 T2 词表：`revert-change` / `rollback`（只指镜像回退）/ `resync` / `set-resources` / `set-probe` / `restore-probe` / `set-replicas` / `scale-out` / `report-only` / `no-fix` / `human:…`）。**有 `policy_allowed_action` 的行按两层列判**：合并的动作不在允许列里（或没起作用）才算错误动作；类别 / 精确动作 / 策略正确结果按 `expected_platform_behavior`（空则用允许列）判。同一行按旧列 `expected_action` 的判定**并列保留**（JSON 的 `legacy_basis`、每次运行汇总的 `Legacy`、记分卡的 `action_basis`；报告里错误动作列标 `(legacy n)`、每次运行一张「Action basis differences」表、`## Action basis: layers vs legacy` 按臂汇总），v0.1 以来的历史数字可以直接对照。这些行读操作名时取插件后的第一个词（`gitops set-replicas = 8` 记为 `set-replicas`，旧口径会记成 `8`）。`-policy` 只作用于旧列。**没有两层列的答案文件，输出与以前逐字节相同。**
- **按集合加载答案**：同一个题号可能出现在不同集合里，所以一个集合一个答案文件：`-key` 可重复，写成 `-key [集合=]路径`（集合名取前缀，没有就取文件的 `set` 列，同一文件里必须一致）；运行写成 `LABEL@集合=DIR`。只给一个答案文件时照旧写 `LABEL=DIR`。
- **动作策略**：默认见 `score/policy.go`（只有可逆、可校验的动作才自动做：回滚引起故障的变更、单对象漂移的 resync；其他一律只出报告；对照不动作）。`-policy` 可覆盖：`expected_action<TAB>kind(fix|report|none)<TAB>ops`（`*` 任意，`-x` 排除）。
- **逐题表**：状态（`undetected` 从未有告警 / `no-incident` / `no-conclusion` 有 incident 但没有结论 / `concluded`）、根 incident（不是总取第一个：先看根目标、再看谁的修法把它修好、再看有没有结论）、W / O 对不对（模型结论里没有时按规则路径取：类别隐含的轴；`config_drift` 的 W 从漂移差异取；`[any inc ok]` 表示别的 incident 对了）、动作（汇总场景内**所有** PR，含重试、缓解、撤销）、类别对不对 vs 精确动作对不对、是否修好（`recovered` 且有合并的根修法）、错误动作、MTTR、重复 incident 数、模型调用、tokens。
- **错误动作**单独列出：合并了但没起作用（not-effective / regressed），或答案是人工动作 / 不动作时合并了任何东西（有两层列的行：动作不在 `policy_allowed_action` 里）。撤销 PR 单独计，不算动作。
- **对照场景**：不开 PR、不动作、没有 `not_a_fault` 以外的结论才算对。
- **重复运行**：每题 `k/n` 通过率和「翻转」数（同一个臂重复之间结果不一样的场景数）= 这个臂自己的噪声；作废的运行（`invalid`）列出但不计分。
- **臂与臂比较**（无模型基线 vs 模型、证据开 vs 关）：以第一个 LABEL（或 `-ref`）为参照，逐题差异表 + 配对计数（变好 / 变差 / 不变）+ 精确符号检验。
- **小样本**：所有表先给计数；n < 30 的表会写明「只是场景计数，不是总体比率」。差异不超过重复之间的翻转数就不是发现。
- **共识口径（规则版本 `yardstick-v1`，冻结）**：找对根因位置（W）除了「主告警」和「任一告警」，还按一场景一次运行里**所有**事件的共识判。规则：①对象是所有非辅助事件（`baseline-undo` / `regression-watch` 排除）；②诊断编号（`Diagnosis.id`）含 `/correlated/` 的事件是共用诊断的重复，排除；③没有结论（`conclusion.category` 为空）的不计票；④每个事件的 W 取结论的 `where`，没有就按类别查 `decide.AxesOf`，`config_drift` 再按漂移内容推，仍得不到的不计票；⑤得票最多的 W 是共识 W，并列取最早创建（`CreatedAt`，再按事件编号）的事件的 W；⑥没有任何事件计票 = 这次运行算找错，同时单独计为「无结论」（`no_diag`），不和「结论错」混在一起；⑦共识 W 在 KEY 的 {W, W_alt} 里算找对。控制场景不参与。**共识只是评价规则，不是模型的置信度**，也不是「多数表决保证正确」（3 个里 2 个对不等于 67% 概率）。改规则要升版本号并重算全部历史。
  - 新列（只加不改，旧列数值和含义不变）：每个场景 `w_consensus` / `w_consensus_ok` / `no_diag`（另有 `consensus_votes` / `consensus_voters`、`ai_total` / `ai_ok`）；每次运行汇总 `ConsOk` / `NoDiag`；报告的逐题表加「consensus W」列，重复表、「Arms side by side」表加共识与无结论列，臂对参照臂多一张「diagnosis W by consensus」的配对表；JSON 顶层 `yardstick` 是规则版本。
  - **记分卡**（不让一个准确率代表整个系统）：`## Scorecard` 每个臂一行：发现、共识正确、无结论、主告警正确、任一告警正确、模型自主诊断（事件级：诊断者为 ai、非辅助、非共用重复、有 W 的事件里 W 对的比例）、有错误动作的场景、自动修好、每个共识正确的诊断花多少 token（全部故障的 tokens in+out ÷ 共识正确数）。错误动作、修好沿用原定义。
- **完整度检查**：KEY 里的场景是「应有场景」。运行目录里没有结果的场景在报告里写 `NO RESULT (not run or not finished)`，**不是找错、也不是没发现**，不进任何分母；每次运行汇总给出「有结果的场景数 / 应有场景数」（缺了会有 `INCOMPLETE` 提示），重复表标 `(+n NO RESULT)`，JSON 里 `no_result`。作废（`invalid`）的运行仍是另一类，也不计分。
- **机制标记 `-marker 名称=字符串`**（可重复）：新增的文字有没有到达模型。对每个臂的每个场景统计「有结果的有效运行里，该场景 `incidents.json` 含这个字符串的运行数 / 有结果的有效运行数」，输出 `## Mechanism markers` 表和 JSON 的 `markers`；若场景目录下有 `state/ai-runs/*.json`，另统计其 `context_docs` 里含该字符串的运行数（不是必需）。字符串按原样或 JSON 转义后的形式都匹配。

## 回放（replay）

只重跑告警之后：上下文 → 诊断（规则 + AI）→ 提案 → 闸门 / 修复插件检查 → 事件的终态。不用集群，几十分钟给出反馈。

- **fixture**（`zoo-replay/v1`，每个场景一个 JSON）：第一波事件（最早的那个起 5 分钟内、最多 3 个、目标 workload 优先）经过上下文
  之后的症状、live 诊断的时刻、复核过的查询结果、场景当时 gitops 仓库的 `storefront/`（tag baseline + 场景的 git 步骤，确定性
  生成）和渲染结果、一份 Prometheus TSDB 拷贝的 id。live 运行结束时 runner 自动拷 TSDB（`$W/replay/tsdb/<id>`，留最近 7 份，
  每份几百 MB，不进数据仓库）并写 `<run>/fixtures/`。`zoo.sh replay` 默认读 `$REMEDY_DATA_REPO/zoo/replay/fixtures/` 下最新的一组
  （`ZOO_FIXTURES` 可指定）；没有 TSDB 的 fixture 只有记录下来的查询结果（「部分」，默认不用）。
- **回放时**：本机 docker 起一个 Prometheus（和 zoo 同版本）读 TSDB 的副本；每个事件一个代理（没带时间的查询 = 规则的查询，
  钉在 live 的评估时刻；AI 的查询也在这个时刻，`"at":"start"` 的在症状开始时刻，design §4.2「证据的时刻」），全新的状态目录、gitops 仓库（localgit：开 PR = 一个分支）、经验库；
  `remedy once --symptom` 和 live 同一个二进制，最多再跑两轮。有 TSDB 时 `recent_change` 重新查；配置的 intake 规则会忽略的
  告警不回放。
- **输出**（`$REMEDY_DATA_REPO/zoo/replay/results/<label>/`）：`summary.md`（每个场景 N 次的主事件诊断类别分布、修法 / 止血、
  闸门 / 插件 / 终态、是否符合期望、平均用时、AI 调用次数 / tokens / 费用）、`replay.json`、每个事件的 remedy 日志。
- **测不了**：合并之后的事（上线、确认、重新诊断、`resolved` / `mitigated`）、告警的时机、事件之间的去重。「开 PR」是回放里
  最好的结果；期望 resolved / mitigated 的场景在回放里算「对」= 诊断对 + 开出了期望的那个修法的 PR。
- **TSDB 跟着结果走（`ZOO_FIXTURE_TSDB=on`）**：TSDB 副本留在机器上、7 份之后被删，fixture 只能在那台机器上、一段时间内回放。
  开了这个开关，live 运行结束时 runner 把副本里覆盖本次事件的部分（与 [最早症状 − 3h, 最晚诊断 + 30m] 重叠的 2h 块，窗口超过
  最后一块时再加 head）打成 `<run>/fixtures/<id>.tsdb.tar.xz`（没有 xz 用 gzip），一次运行一份，覆盖这次运行的全部场景（几十 MB）。
  队列的归档带上 fixture（每场景几十 KB），这个包单独流式拉回控制端、按大小核对后从机器上删掉（控制端剩余空间不足 20 GB 时留在机器上）。
  回放时把它解到 `<replay>/tsdb-keep/<id>`（不会被清理）。
- **带模型的留痕回放答新查询**：`remedy replay --live-model --answer-unrecorded prometheus,kube,logs,pg`：模型问了留痕里没有的查询时，
  由场景 remedy.yaml 里配置的数据源回答，配置要指向证据的副本（上面这个包上的 Prometheus、`fakekubectl` / `fakepsql` 读
  `ZOO_SNAPSHOT=on` 的冻结快照），**不要指向活的集群**；没带时间的查询钉在当时的诊断时刻。每行 `unrecorded_by_source` /
  `answered_by_source` 按数据源计数。

## 定期评测（2026-12-03 起：空闲时，不再固定 01:45）

`nightly.sh`（可选。macOS：LaunchAgent `local.remedy-zoo-nightly`，**每 30 分钟检查一次**（`StartInterval`），`launchd/install.sh [--remove]`；
Linux：cron / systemd timer 每 30 分钟调 `e2e/zoo/nightly.sh`）：

- **什么时候开始**：动物园锁空着（没有人 / agent / 别的评测在用集群），**并且**（main 有还没评测过的提交，或者上一次完整评测结束已经超过 24 小时
  `NIGHTLY_MAX_AGE`）。否则立即退出。没有时间窗口、没有 08:00 截止、不再等共用 GPU 的其他任务：模型小而常驻，GPU 可以同时服务。
- 跑 main 分支（`$W/src`，main 的一个 worktree，每次切到最新的 main）：run-1（12 场景）→ 回归回放 → heldout（留出集）→
  run-2 → run-3，两个 lane，只用本地模型（`$ZOO_MODEL`）；稳定性表；整个评测期间持有动物园锁。
- **记录**：每次运行在自己的目录写 `run.json`（模型、提交、开始 / 结束时刻、状态、触发原因）：`zoo/<日期>/`，同一天已经有一次运行时
  `zoo/<日期>/eval-<HHMM>/`；`$W/nightly/last-eval` 记最后一次的提交和结束时刻。`$REMEDY_DATA_REPO` 是 git 仓库时把这个目录、
  `zoo/ledger.bundle`、回归集合和回归回放结果提交进去（只提交这些路径，不 push；身份 `NIGHTLY_GIT_NAME` / `NIGHTLY_GIT_EMAIL`）。日志 `$W/nightly/<日期>-<HHMM>.log`。
- 失败时集群保持原样，这次运行的目录写 `FAILED.md`，也算评测过（同一个提交 24 小时后再试，不是每 30 分钟）。前提不满足（集群不在、
  Ollama 连不上）只记一行日志，下一次检查再试。
- `NIGHTLY_ESCALATE=1`：用 `remedy.zoo.escalate.yaml`（升级到云端模型 claude-sonnet-5-5，经 claude CLI；`budget_per_day: 2`
  美元的硬上限，按跨进程的调用记录）。zoo 的数据是合成的，所以允许发给云端模型。
- 试运行：`touch $W/nightly/DRY_RUN && launchctl kickstart gui/$(id -u)/local.remedy-zoo-nightly`（检查一切、打印计划，不跑场景；
  不到期时打印「not due」；`NIGHTLY_FORCE=1` 不管是否到期）。

## 回归 fixture（2026-12-02，design §6.10）

`$DATA/zoo/replay/regression/`：带标准答案的回放题。和每次运行的 fixture 同一格式（`zoo-replay/v1`），多了 `id` /
`expect` / `label` / `origin` / `data_class`。

- **标注来源**只有三种：`zoo-scenario`（场景的期望；回放时以场景目录里当前的期望为准）、`human`、`verified-resolved`
  （平台的修法合并并确认修好）。其余是 `pending-label`：不回放、不计分，摘要里列出。模型自己的诊断永远不是答案。
- **来源**：live 运行（主集合）结束时，没有完全对的场景自动加进来（每个场景最多 2 个）；手动 `zoo.sh regress <fixture 目录>
  [-origin 说明] [场景…]`。TSDB 切片（覆盖事件前 3h ~ 后 30m 的 2h 块，原样拷贝，约 50–100MB）在 `$W/replay/tsdb/regress/<id>`，不参与 7 份的轮换；
  切完用 4 条对照查询和完整副本比对。
- `zoo.sh replay --regression [-n 1] [-replay-deadline HH:MM] [id…]`：回放回归集合；定期评测的 run-1 之后跑一次（n=1）。
- `remedy regress list|check|label|sync`：一览、检查（格式 / 标注 / 残留密钥）、人工标注、从经验库同步人工标注。
- 平台自己也能收集（任何实例，`regression:` 配置，design §6.10）；zoo 的配置把它写到每个场景的 `state/regression/`。
- 写之前脱敏、写之后再检查；`data_class` 只能是 synthetic / personal。

## 横向扫描（2026-12-02，design §6.9）

`remedy.zoo.yaml` 的 `horizontal_scan`（scope namespace，open_prs: true 只因为这里是 lab）：一个根因修法确认修好之后，扫描同一
namespace 的其他 workload 有没有同样的缺陷，报告写到场景的 `state/scan/scan-<事件>.md`（`results.json` 的 `scans`）；有机械修法
的发现开成事件，走正常的提案路径（闸门照旧）。验证题：`ZOO_SET=scan zoo.sh run`（`scenarios/scan/`，不进定期评测）。
手动、只读：`remedy scan --config … --repo … --namespace … --workload … --category … --op … [--fields JSON]`。

## 作业队列（`e2e/zoo/queue`，zoo-queue）

把「场景集 × 模型臂 × 重复次数」排成作业，让所有机器 / 集群不闲着，token 重的模型作业放在便宜的夜间窗口跑。
Go 写的控制器（一台机器上常驻），通过 ssh 把脚本从 stdin 送到各机器执行，不在仓库里放任何机器名、地址、路径、密钥：
机器清单和作业文件都在私有配置里（示例见 `queue/example/`）。

```sh
go build -o bin/zoo-queue ./e2e/zoo/queue          # 或 go run ./e2e/zoo/queue
export ZOO_QUEUE_CONFIG=queue.yaml                  # 或 -config
zoo-queue check                                     # 校验配置和作业文件（拒绝的作业会写明原因）
zoo-queue probe                                     # 只读：每个集群现在能不能被队列接手，不能的话为什么
zoo-queue plan JOB                                  # 一个作业的场景分片（按 zoo-split 规则）
zoo-queue start                                     # 启动控制器（后台）；-foreground 前台
zoo-queue status                                    # 什么在哪跑、队列、ETA（-json）
zoo-queue add more-jobs.yaml                        # 追加作业，运行中的控制器下一轮就会看到
zoo-queue report                                    # 按作业 / 模型 / 窗口 / 机器汇总 token、耗时、重跑（-json）
zoo-queue stop [-no-wait]                           # 不再开新批次；在跑的批次在当前 chunk 结束后停下
zoo-queue cancel JOB                                # 杀掉作业在跑的批次（整个进程树），以后不再开它，重跑也不开
```

**机器**（配置里的 `machines`）：标签、ssh 目标（空 = 本机）、`shell`（读 stdin 的 shell 命令，WSL 之类可以包一层）、
`repo`（跑 zoo 用的检出）、`keys`（臂的 key 名 → 这台机器上的 600 文件；只有跑模型作业的机器需要）、`guard`
（空闲内存 / 负载门槛；`lane2_free_mem_mb` 不够时只用 1 个 lane）、`clusters`（每个集群：`work_dir`、`lanes`、
`ledger_base`、`nomodel_config`（只作后备，见下）、`health_cmd`（在机器上跑，非 0 = 集群不健康，不接手）、`health_why`（health_cmd 失败时跑，输出压成一行写进 status 的原因：亮着的告警、zoo 里的 NetworkPolicy 及其年龄）；顶层 `auto_reset: {unhealthy_probes, min_interval_minutes}`（默认关；没有任何 runner / 锁 / 外部驱动 / hold 文件的集群连续这么多次探测都不健康，队列自己复位一次 `zoo.sh start`，同一集群 `min_interval_minutes`（默认 120）内不再复位，复位后仍不健康就留给人，不循环复位）），探测还报告“批次起不来”的两种情况（没有任何 runner 时）：`stray`（占着 zoo 锁的游离 port-forward）和 `bad_rules`（last-applied 里带 resourceVersion、之后任何 apply 都会失败的 PrometheusRule）；队列对这样的空闲集群立刻执行 `heal_cluster`（停掉游离进程、删掉坏规则、清掉完整性基线），复位和 `batch.sh` 的规则同步失败重试也先做这一步。`shared_refs`（这台机器的
集群可以同时跑不同的 ref）。顶层 `ref_source`：控制器这边的仓库，远端机器缺某个 ref 时从这里打包送过去（默认：第一台没有 ssh 的机器的 `repo`）。
配置文件改动后，控制器下一轮会重新读其中的 `sets`（其他项要重启控制器才生效，日志会提示）。一个集群同一时间只有一个任务。

**作业**（`jobs.yaml`）：`id`、`set`（`main` / scenarios 子目录 / 配置里定义的集合）、`arm`（`{backend,url,model,
reasoning_effort,max_tokens,key}` 或 `none` = 不带 `ai:` 的 zoo 配置）、`env`（覆盖项，写进批次的 `zoo.env`）、
`ref`（跑哪份代码：提交 sha 或 tag，不接受 `main` / `HEAD` / `latest` 这类会动的名字；空 = 机器上 `repo` 原样；作业排好后 ref 固定，作业文件里再改只会在日志里提示，换 ref 要加新作业）、`repeat`、`shards`（`auto` = 作业能用的每个集群一份）、`priority`（小的先）、`window`（`any` | `night`）、`depends_on`、`unit`、`max_reruns`（默认 2；写 0 = 不重跑）、`machines` / `clusters`
（可选白名单；`clusters` 写 `机器/集群`，把作业钉在一个集群上）、`lanes`、`exam`、`disabled`。任务 = 作业 × repeat × shard；场景集按 zoo-split 规则确定性切分
（按 `category` 分组，组按名排序，组内按 id 排序，轮流分，第 k 组从第 k mod N 份开始；每份内按类别轮转、独占场景最后），
N 份就是 N 个分片，没有随机。**同一个 `unit` 同一个分片的所有任务落在同一台机器上**（第一个任务开跑时钉住），所以同一对 on/off、
同一个比较单元的各次重复可比；同一遍里的不同分片可以落在不同机器上（机器空出来就来领下一个分片，分片内容不变，每个场景实际在哪台机器跑会记录下来）。

**接手规则**（只在空闲时接手）：集群同时满足下面几条、并且连续 `quiet_probes` 次探测都满足，才会被接手：
没有 `zoo-runner` / `zoo.lock` 持有者（探测用 `[b]in/zoo-runner` 写法，不会匹配到自己）、没有 `~/.zoo-hold`、
内存 / 负载在门槛内、`busy_cmd`（在机器上跑）和 `busy_local`（在控制器上跑）都不返回 0。
和别的驱动（例如一个自己认领单元的矩阵驱动）并存的约定：对方保留自己的认领；在 `busy_cmd` / `busy_local` 里写
「对方还在用或还可能认领这个集群」的判断（退出码 0 = 忙），队列只接手对方不用的机器 / 集群。
**接手的节奏**（`queue.yaml`，都是可选项）：`quiet_probes`（连续几次探测都空闲，默认 3）**并且** `quiet_seconds`（从第一次空闲探测起至少
这么多秒，默认 `(quiet_probes-1)*poll_seconds`，即原来的行为；可以写小，例如 20）。`poll_seconds`（默认 60）是没有事时的轮询间隔；有事时
（批次刚开始或刚结束、有任务在等一个还没安静下来的集群）下一轮在 `fast_poll_seconds`（默认 5，不超过 poll_seconds）之后，所以安静窗口被
真实地、每几秒探测一次地检查。`running_poll_seconds`（默认 0 = 关）：在两次完整轮询之间，每隔这么多秒只看一眼正在跑的批次（轻量轮询：不探测别的集群、不派发）；批次一结束就收尾、放出集群并立刻做一次完整轮询，所以结束被发现的延迟从最长 `poll_seconds` 降到这个值。作业文件、`state/KICK`、`STOP` 文件、`cancel` 请求变化时控制器一秒内醒来，不再等满一个轮询间隔。
**复位**：`zoo-queue reset 机器/集群`（或 `all`）在那台机器上分离地跑 `zoo.sh start`（集群没起就先起、应用规则、每条线复位到基线并写干净印记），日志在 `<work>/queue/reset-<时间>.log`；队列正在这个集群上跑任务时默认不动，`-force` 才复位。配置里写 `reset: rebuild` 时，队列的每次复位（取消后、`auto_reset`、`zoo-queue reset`）改跑 `zoo.sh rebuild`：删除集群、按原来的泳道重建，再像 `start` 一样复位到基线（同一把锁）。复位只能撤销它知道的东西，重建连"不知道的残留"一起清掉（2026-12-13：被取消批次留下的负载程序让两个集群复位多次都不干净）。实测带镜像缓存、4 台机器 13 个集群同时重建：67–297 秒可出题（复位中位 254–343 秒）。默认仍是 `start`。
**取消作业**（`zoo-queue cancel JOB`）杀掉它的批次后，控制器**立刻**对被杀批次的集群做同样的复位，不再等下一个批次开场去清（以前集群会被留成「不健康」、控制器不再给它派活，只能手工复位）。
**热备线**（`ZOO_SPARE_LANES=N`，默认 0 = 关；队列里在作业的 `env` 写）：一个集群里「同时跑几个场景」（`ZOO_LANES`）和「线的数量」解耦，多出 N 条备用线。一个场景结束，那条线立刻交给后台复位，下一个场景拿一条**已经复位好**的线（最近复位的优先），只做跳过复位的那套检查（印记、pod UID、gitops、`kubectl diff`、门槛），不等复位。复位 60–120 秒、场景约 5 分钟，所以有备用线时复位藏在另一条线的场景后面。并发 1 + 备用 1 只用现有两条线；并发 2 + 备用 1 需要第三条线：`zoo.sh lanes zoob zooc`（集群内存要给够，3 条线约多 1 GB，建议 `ZOO_MEMORY=6g`）。备用线最多 `ZOO_SPARE_MAX_AGE`（默认 10 分钟）老，超过就重新复位；注入时它比整套复位后的线老（后者 1–3 分钟），压测一直在写库，表大小和 pod 年龄会大一些。开了备用线，`ZOO_RESET_SKIP` 自动为开。批次结束时用过的每条线都被复位并写印记。
**建集群的速度**：`zoo.sh up` 里能同时做的事现在同时做（建集群的同时构建商店镜像；然后导入镜像、kube-prometheus-stack、Chaos Mesh 三路并行；最后各部署的就绪等待并行）；商店镜像和源码没变就不重新构建（`ZOO_REBUILD_IMAGES=1` 强制）。每台机器运行一次 `zoo.sh cache` 建四个镜像拉取缓存（docker.io、quay.io、ghcr.io、registry.k8s.io，四个 `registry:2` 容器在 docker 网络 `zoo-net` 上），之后 `up` 自动用它们（`ZOO_NO_CACHE=1` 不用；`ZOO_K3D_EXTRA` 可以给 k3d 加别的参数）。实测一台机器上：串行 123 秒 → 并行 57 秒 → 加缓存 46 秒（其余时间是 k3s 自己引导系统组件的 20–25 秒）。`zoo.sh rebuild [LANE…]` 删除集群并重建（再加上点名的线），工作目录（gitops、数据库基线、经验库、结果）保留，gitops 回到基线标签：被取消或坏了的集群重建比复位快（约 1 分钟，含两条线 56 秒）。新集群建好后要再等几分钟 SLO 告警稳定（第一次复位 2–4 分钟）才能考试。
**对照实验**（作业文件顶层 `experiments:`，和 `jobs:` 并列）：一次对照写一次，展开成作业。

```yaml
experiments:
  - id: skipab
    set: v5
    ids: [api-image-pull-always, web-metrics-port-renamed]   # 场景
    arm: none                                                # 模型臂，写法同作业
    ref: <提交>                                               # 臂自己没写 ref 时用它
    arms:
      - {name: off, env: {ZOO_RESET_SKIP: "off"}}
      - {name: on,  env: {ZOO_RESET_SKIP: "on"}}
    reps: 4
    judge: {control: off, detect_median_diff_s: 20, same_detection: true, same_outcome: true, no_invalid: true,
            min_gain: [{metric: first_injection_s, seconds: 50}]}
```

默认每个（重复、场景、臂）一个单场景批次（`batch: set` 则每个（重复、臂）一个批次，含全部场景），作业编号 `<实验>-r<重复>-s<场景序号>-<臂>`；**臂交替**（谁先排随重复和场景变化，白天夜里、机器负载对每个臂一样；`interleave: false` 关掉）。臂可以各写 `ref`、`env`、`clusters`、`machines`（把臂钉在不相交的集群上）。`zoo-queue experiment list | plan ID | report ID [-json]`：列出、看展开成哪些作业、看每个臂的结果和对 `judge` 的裁决。`judge` 是**事先写下的标准**，没跑完时裁决是 `insufficient`（每个臂的批次数不到 `min_batches`，默认 重复数×场景数），跑完才是 `pass` / `fail`；判据：每个场景检测率相同（`same_detection`）、结局相同（`same_outcome`）、「注入开始→检测」秒数的中位数之差不超过 `detect_median_diff_s`、没有无效（`no_invalid`）、速度指标（`task_total_s` 任务总长、`first_injection_s` 第一次注入距任务开始、`opening_reset_s` 场景前复位）比对照臂至少快多少秒（`min_gain`）。报表读控制器归档的 `results.json` 和 `clean.json` 与任务时间，不解析日志。
**AI 调查预算的开关**（环境变量，不写 = 配置原样）：`ZOO_AI_MAX_TURNS`（模型最多再要几次证据，1–40）、`ZOO_AI_MAX_QUERIES`（证据查询总数上限，1–100）。值越界或配置里没有那个键会直接报错（静默用了默认值的对照什么也没比）。用在对照实验里只改这一个量：`arms: [{name: t10, env: {ZOO_AI_MAX_TURNS: "10"}}, {name: t20, env: {ZOO_AI_MAX_TURNS: "20"}}]`。`ZOO_AI_SAMPLES`（投票）随 `ai.samples` 在 2026-12-16 删除，设了就报错。
`ZOO_KUBE_OBJECTS=on` 给 AI 加上只读的 Kubernetes 对象调查源（`kube:`，配置段 `kube_objects:`，用日志段同一份 kubeconfig；值写错或配置里没有日志段会报错）。
**冻结证据回放（`ZOO_SNAPSHOT=on` + 回放；设计 research 里的 DIAGNOSTIC EVIDENCE REPLAY v0.2）**：回放原来只冻结了指标（TSDB 副本）和报警当时的上下文，AI 自己读 Kubernetes 对象、日志、数据库的来源在回放里没有集群可连。现在 live 运行设 `ZOO_SNAPSHOT=on`，在**平台第一次诊断开始前一刻**（第一次 SLO 告警之后、第一次诊断之前）把这些来源会回答的东西冻结到 `<场景>/snapshot/`（约 2 秒）：`kube/<kind>.json`（约 30 种，全集群，含准入、混沌类自定义资源，**不含 Secret**）、`logs/<ns>/<pod>/<容器>[.prev].log`（记 Pod UID、容器 ID、重启次数、行数、是否截断）、`pg/<固定查询>.out`（记查询定义哈希）、`manifest.json`。**清单**对每一项记采集起止时间和状态 `ok / empty / absent-kind / error / timeout / denied / not-run`（没采到不等于不存在；失败的保留原始错误文本），还有三个时间（快照参考时刻、采集区间、第一次告警与诊断不早于）、渲染配置哈希、可见性（哪些来源开着、条件受限或对等、开关；无路径）、`validity`（完整性、时间跨度；只表示"在窗口内且采集完整"，不表示跨系统原子一致）和内容寻址的 `snapshot_id`（任一内容、状态或时间不同就是另一个快照）。`-make-fixtures` 把它拷成 `<fixtures>/<场景>.snapshot/` 并校验，再把模型**实际读到的每次调用**（来源、参数、结果与哈希）写成 `<场景>.trace.json`（观察到的工具轨迹，和"所有可得证据"分开）。回放开始前**校验快照的哈希，不符直接拒绝**；有快照时 `logs` / `kube_objects` / `external_actors` / `db_observe` 指向"假 kubectl / 假 psql"（runner 二进制的子命令 `fakekubectl` / `fakepsql`，只读），**可见性完全取自真实运行**（真实里关着的来源回放里也关着，真实里没有的开关回放里也没有），没快照就像以前一样删掉这些段。假命令按状态返回真实语义；快照里没有的返回 `ReplayError`，不支持的操作（`describe`、`exec`、`-o yaml`、`--watch`、自由 SQL ……）返回 `ReplayUnsupportedOperation`，**绝不返回空或伪造成功**；冻结文件损坏是 `ReplayError`，不伪装成集群错误。回放结果记录 `snapshot_id` 和证据模式 `SNAPSHOT_REPLAY_FIXED`。回放不能回答的：自由写的 SQL、快照之后才发生的变化、任何写操作。\n**题目有效性验证（`ZOO_VALIDATE=on`，不用模型、不跑 remedy）**：一道故障题要先证明"问题与答案无歧义"才能用。验证模式依次检查：①注入生效（`inject.verify`）；②SLO 类告警（预算燃烧 / 指标缺失）300 秒内触发（对照题：不得触发）；③**答案可见**：场景文件里的 `witness`（可多条；`promql: ... expect: ...` 或 `kubectl: [...] contains|absent: ...`；节点级用 kubectl exec 进特权 pod，这是验证器用的）在第一次告警后 60 秒全部成立，即答案里那个对象上异常真的存在；④**不是自愈**：第一次告警后 180 秒症状仍在；⑤**症状由所述根因产生**：只执行 `counterfactual.steps`（移除根因的那一步），SLO 告警在 `within`（默认 10 分钟）内消除。没有 witness、没有 counterfactual、任一检查不成立都判失败，题退回。结果在每个场景目录的 `validation.json` 和 results.json 的 `validate`。作业用 `arm: none`、`env: {ZOO_VALIDATE: "on"}`。

**评分记录（`ZOO_LIVE_ACTIONS=on` / `ZOO_FREE_REPAIR=on`，2026-12-18，`runner/fprecord.go`）**：results.json 每道题多写全权限评分要的键：`changes`（从审计日志 `state/live-audit.jsonl` 里成功的修复命令读出的改动：对象 `Kind/命名空间/名`、库内对象 `DatabaseObject/…`、`DatabaseRole/…`、仓库提交 `Commit/-/<sha>`；只读命令不记；臂开着但没改东西写 `[]`）、`commands_n`（修复命令数，自由模式每条终端命令都算，取证命令不算）、`model_turns`（自由会话的模型调用次数；结构化动作 0）、`time_to_recover_s`（第一个改动到恢复）、`contaminated`（污染原因，运行照旧判无效）、`collateral_facts`（破坏性的库语句、新建 / 删除的对象——只记事实；"是否在原因之外"要答案的 fix_scope，由评分器判，不写 `collateral`）。场景可以写 **`cause_check`**（同 witness 写法；故障在时成立、原因去掉后不成立，要写原因本身而不是症状）：每次运行结束、清理之前核一次，全部不成立写 `fix_check: pass`，有一条成立写 `fail`，读不出来不写；验证模式两头都核（告警后 60 秒必须全部成立，反事实恢复后必须全部不成立）。
**运行器不扮演审阅人（`ZOO_NO_MERGE=on`）与门禁绕过标注（`ZOO_MARK_GATE_BYPASS=on`），默认都关**：默认运行器看到 PR 打开就合并并 `kubectl apply`（相当于自动同步），"resolved" 测的是平台加运行器的合体。`ZOO_NO_MERGE=on` 时运行器不合并：PR 留着（正文和 diff 照样存进 `prs/`），PR 打开就算这个事件在本次运行里结束，results.json 里 `pr_opened` 与 `merged` 分开记（开关开时才有 `merged` 字段）。`ZOO_MARK_GATE_BYPASS=on` 只做记录、不改行为：remedy 日志里出现准确率门禁 / 止血门禁被 `gate.lab_bypass` 绕过时，结果记 `gate_bypassed: true` 并加一条说明，汇总表的 PR 一栏标"生产配置下会被挡住"。

**领域诊断（`ZOO_DOMAIN`，`domainknobs.go`；2026-12-15 起平台默认开）**：平台只要配置了模型就默认开领域诊断（分诊 + `network`、相近故障清单，`vocab: v0.3` 时再加 `node`）。**不设**：配置逐字节不变，用平台默认（开）。**`ZOO_DOMAIN=off`**：加 `domain: {enabled: false}`，关掉领域诊断（与之前的模型诊断逐字节相同），对照用。`ZOO_DOMAIN=on` 显式加 `domain: {triage: true, experts: [network, lookalike, node], checklist: <仓库>/eval/discriminate/k8s-lookalike.yaml}`，`ZOO_DOMAIN=all` 同样但 `triage: false`（全部专家，对照组）；这两个要 `ZOO_VOCAB=v0.3`（节点专家用 `node_component` 命名），否则报错；代码专家不加（线上没有代码来源）。配置里已有 `domain:` 一节时 `off/on/all` 都报错。

**离线留痕（`ZOO_TRACE=on`，`traceknob.go`；默认关）**：在渲染出的 remedy.yaml 末尾加 `trace: {enabled: true, dir: <场景>/traces}`，平台把每次处理事件的留痕（各环节的结论或弃权理由、数据源查询、模型调用、决定）写进场景的结果目录，随结果一起归档，之后可以用 `remedy replay --trace <场景>/traces --config <场景>/remedy.yaml` 离线重放。不设 / `off`：配置逐字节不变。其他值、或配置里已有 `trace:` 一节，报错。

**诊断仲裁（`ZOO_ARBITRATION=first|conservative`，`arbknob.go`；默认不设）**：在渲染出的 remedy.yaml 末尾加 `pipeline: {arbitration: <值>}`（平台设计书 §6.33）。`conservative`：第一个结论之后不用模型的环节照样跑，结论互相冲突时只出报告、不动手；规则的结论是最终的，模型不会只为仲裁而调用。不设：配置逐字节不变（平台默认 `first`，第一个结论为准）。其他值、或配置里已有 `pipeline:` 一节，报错。

**下一场考试的条件开关（`ZOO_VOCAB`、`ZOO_GEN1_FIXES`、`ZOO_ACTION_ALLOW`），默认都关；不设 / `off` 时渲染出的 remedy.yaml 逐字节不变**（`gen1knobs.go`）：`ZOO_VOCAB=v0.2` 加一行 `vocab: v0.2`（词表 v0.2：位置 `admission`、结论字段 `culprit_object`，results.json 的事件记录里也带 `culprit_object`）；`ZOO_VOCAB=v0.3` 加一行 `vocab: v0.3`（v0.2 的全部再加位置 `node_component`：节点 / 控制面的系统组件，只出报告，`culprit_object` 写 `Node/-/<节点>` 或组件自己的 pod；评分器的 `-drift-table v2` 不用改，漂移推位置表不产出这个位置，答案表的 W 直接写 `node_component` 即可）。`ZOO_GEN1_FIXES=on` 和以前一样加 `workload_spec: true`，并打开 #156 留下的平台开关：`verify` 加 `discriminating: true` 与 `cure: true`、`gate` 加 `exclude_rollout_cures: true`（某个键已经写了报错）；部分名只剩 `resolved`（只开这三个）；写了不认识的部分名报错。**2026-12-15 删除**：部分 `config_refs`（`workload_spec` + `recent_change.config_refs`）和 `facts_only`（`recent_change.facts_only`）随平台开关一起删除（单独打开的考试里没有减少越位），点名它们报错（说明已删除），不会悄悄不开就跑。**`ZOO_AI_CHALLENGE`（质疑者，`ai.challenge`）同日删除**（评测里它挡掉了 98% 的正确结论）：设成 `off` 以外的值报错。`ZOO_ACTION_ALLOW=<文件>` 读跑道机器上的这个 YAML 文件（内容就是 allow 段本身：`min_confidence`、`needs_human`、`rules`、`default`、`mitigations`），按平台的检查验一遍后原样缩进放进 `action_policy: {allow: ...}`；文件不存在、键不认识、动作或操作名不认识、配置里已有 `action_policy` 都报错。

**学习闭环的开关（`knowledgeknobs.go`，2026-12-16；不设时渲染出的 remedy.yaml 逐字节不变）**：`ZOO_KNOWLEDGE_DIR=<绝对路径>` 把 `<目录>/rules`（带 knowledge/v1 信封的学来的规则）加进 `rules:`，并打开 `knowledge_runtime: {shadow: true}`（状态生效：影子条目只记录、已降级的不求值），`<目录>/overrides.yaml` 存在时作为覆盖文件；和 `ZOO_KNOWLEDGE_SHADOW=off` 一起报错。`ZOO_KNOWLEDGE_SHADOW=on` 只开 `knowledge_runtime.shadow`、不加条目（对照组用同一个开关）。`ZOO_LEDGER_LABEL=off`：运行器不往动物园账本写标准答案的标注（也不写代填的结果），账本里只有平台自己记的结果——学习和统计只看平台自己的验证，答案表只在 results.json 里当外部裁判。`ZOO_LEDGER_EXPORT=on`：每个场景结束后把它的事件的结果（已合并的或还在账本 PR 上的）拷到 `<输出>/<场景>/ledger/outcomes/<年>/<键>.json`，随批次归档带回控制器；`runner -collect-outcomes <实验账本目录> <运行目录>…` 把它们合并成一个实验账本目录（同一文件只留一份，同一键两个不同的结果报错），给 `remedy knowledge stats --dir` / `screen --dir` 读。`ZOO_LEDGER_CASES=on`：配置里打开 `ledger.cases`，每个结果连同它的案例（诊断时看到的症状，含平台写的 `remedy_*` 事实，标上 `data_class` synthetic）一起记进账本；和 `ZOO_LEDGER_EXPORT=on` 一起时案例也导出到 `<输出>/<场景>/ledger/cases/<类别>/<编号>.json`，`-collect-outcomes` 一并合并到 `<实验账本目录>/cases/`，给 `remedy learn --evidence symptom` 读。加 `-collect-git`：把这个目录变成本地 git 仓库（没有就 `git init -b main`，有就要求当前在 main），收进来的 `outcomes/`（导出了案例时还有 `cases/`）在 main 上提交一次；之后 `remedy learn --ledger <目录>`、`remedy knowledge apply --ledger <目录> --pr` 在上面开本地 PR，人用 `remedy pr merge` 合并。只在本地，不推送到任何地方。作业队列：作业写 `knowledge: <控制器上的目录>`（要有 `rules/`）时，每批把 `rules/*.yaml` 和 `overrides.yaml` 发到 `<work>/queue-knowledge/<作业>`，并给运行器设 `ZOO_KNOWLEDGE_DIR`（和作业 env 里的 `ZOO_KNOWLEDGE_DIR` 一起写拒绝）；作业的 ref 里的运行器没有这些开关（没有 `knowledgeknobs.go`）而作业用了它们时，批次以 9 结束，不会悄悄不开就跑。

**准确率闸门冷启动的开关（`coldstartknobs.go`，2026-12-17；不设时渲染出的 remedy.yaml 逐字节不变）**：`ZOO_GATE_COLDSTART=on` 把 gate 一节的 `lab_bypass` 去掉、加上 `cold_start: true`（要求 `ZOO_REVERT_ONLY_CAUSE=on`，和平台一样）。`ZOO_COLDSTART_MERGER=careful|all`：运行器扮演审冷启动 PR 的人（只管冷启动 PR，别的 PR 照旧）：`careful` 按答案表、和评分器的动作判定一样判——诊断位置对（where 是答案的 `W` 或 `W_alt`；双方都写了病根对象时还要 `culprit_object` 一致，不比命名空间）、并且 PR 的操作被答案允许（`policy_allowed_action`；没有这一列时按评分器读 `expected_action` 的规则）才合并，否则关闭并写具体理由（"诊断错: 位置…/病根对象…" 或 "修法错: 操作…"）。不比诊断类别名（2026-12-17 第一阶段：调度门那题诊断和撤销都对，只因类别名写成 config_regression 被关掉）；`all` 全部合并（橡皮图章）。答案表只在合并这一步读，诊断和平台的任何决定都看不到。它还把这个场景的账本 PR 按平台写的原样合并（看过的人），并用同一个判断回答抽查（`label_source: audit`；两种模式都这样判，抽查逼人真判断）。要求 `ZOO_GATE_COLDSTART=on`、`ZOO_LEDGER_LABEL=off`（否则运行器自己的标准答案标注会顶替合并标签）和 `ZOO_COLDSTART_KEY=<文件>`：合并人的答案表，评分器同格式的 KEY TSV（读 id、W、W_alt、expected_action、policy_allowed_action、culprit_object 几列）；相对路径从场景集目录读（队列的场景集把它和场景放在一起发过去；读场景只读 `*.yaml`）；选中的每个场景都要有一行，否则不开跑。作业用了 `ZOO_COLDSTART_KEY` 而 ref 的运行器不认它时，批次以 9 结束。`ZOO_LEDGER_SEED=<绝对路径>`：第一个场景之前，把 `<目录>/outcomes`（`runner -collect-outcomes` 的输出）里动物园账本还没有的结果提交到账本主分支——跨批次串起来的账本（配合 `ZOO_LEDGER_EXPORT=on` 写下一段）。results.json 的事件多两个字段：`cold_start`（诊断是冷启动档）、`merger`（合并人做了什么）。作业的 ref 里没有 `coldstartknobs.go` 而作业用了这些开关时，批次以 9 结束。注意每个场景有自己的状态库，"每仓库每天 1 个冷启动 PR"在动物园里按场景算。

**`ZOO_COLDSTART_MERGER=evidence`（2026-12-17，温室实验的教训「全知的人」）**：`careful` 在合并这一步读答案表，等于一个什么都知道的人，结果会把冷启动看得太好。`evidence` 不读答案表（和 `ZOO_COLDSTART_KEY` 一起设会报错），也看不到场景名和场景文字：每个冷启动 PR 由一次单独的模型调用来审（和这次运行同一个后端、同一个模型，自己的提示词 `evidence-v1`），只看人审 PR 时能看到的东西——标题、说明（症状、原因、复核过的证据、排除的修法、确认计划）和 diff。回答 `{decision, verdict, reason}`：合并；关闭并写"诊断错: …"（wrong_diagnosis）或"修法错: …"（wrong_fix）；看不出来（unsure）就关闭但不写这两个词（不算样本）。模型自己的话里出现这两个词会被去掉，只按 verdict 定标签。调用失败或回答读不懂：关闭、不算样本、记为运行错误。抽查用它对这个 PR 的同一个决定回答。**`ZOO_COLDSTART_MERGER_ERROR=<百分比>`**（只配 `careful`）：按这个比例把认真合并人的决定故意判反（该合并的关闭并写"诊断错"，该关闭的合并），抽签由 `ZOO_COLDSTART_MERGER_SEED`（默认 0）、场景和分支名决定，可复算；用来看结果对"合并人永远不错"有多敏感；抽查用同一个（判反后的）决定。每个合并决定（所有模式）都写进 `<场景>/merger/<分支>.json`（模式、决定、理由、判反前认真合并人的决定和抽签值、审查模型的原始回答、输入的哈希、提示词版本），results.json 多一个 `merger_note`（evidence 合并的理由，或判反说明）。不设这两个开关时 `careful` / `all` 和以前一样。

**复位跳过也提交基线标记（2026-12-17）**：`ZOO_RESET_SKIP` 跳过复位时，现在也像完整复位一样提交这条线的基线标记，上一题在这条线上的提交不再算下一题的"最近改动"。注意：平台的上游事实（`remedy_change_upstream*`）目前不看基线标记，回看 2 小时，所以上一题对上游 workload 的提交仍会出现在下一题的上游事实里（完整复位之后也一样）。

**2026-12-16 修复短板的开关（`repairknobs.go`；默认都关，不设 / `off` 渲染出的 remedy.yaml 逐字节不变）**：`ZOO_REVERT_UPSTREAM=on` 往 `action_policy` 加 `revert_upstream: true`（撤回上游 workload 的提交，R1）；`ZOO_REVERT_NETWORK_FIELDS=on` 加 `revert_network_fields: true`（只改了自身网络字段的提交可以撤回，R2）；这两个和 `ZOO_ACTION_ALLOW`、`ZOO_REVERT_ONLY_CAUSE` 合并进同一节。`ZOO_REGRESSION_LAG=on` 往 `verify` 加 `regression_lag_aware: true`（回归看守等过原故障的滞后，R3）。`ZOO_REVIVED_RS=on` 往 `recent_change` 加 `revived_replicasets: true`（发布回到以前跑过的 pod 模板时复用旧 ReplicaSet，它被重新扩容也算一次发布）。`ZOO_REVERT_RECENT_COMMIT=on` 往 `action_policy` 加 `revert_recent_commit: true`（不用模型的最后一个阶段 recent_commit：告警 workload 自己最近一次提交已上线、在症状前 30 分钟内、只改了它自己、改的字段对得上症状那一类能出问题的位置，就撤销它；仍受 `revert_only_cause` 和允许清单约束）。`ZOO_REVERT_CAUSE=on` 往 `verify` 加 `revert_cause: true`（撤销提交修好时核对出事那次提交的改动已从线上对象去掉，才记原因检查；学习闭环第 0 轮）。配置里已经写了同一个键、或值不是 `on` / `off`，报错。

**未验证开关的逐个开关测量（`switchknobs.go`，2026-12-16；不设 = 渲染出的 remedy.yaml 逐字节不变）**：`ZOO_RESTART_REPEAT=on` 加 `restart_limit.repeat: {limit: 2, window: 30m}`；`ZOO_RESTART_INTENSITY=on` 加 `restart_limit.intensity: {limit: 3, window: 30m, backoff: 10m}`；`ZOO_RESTART_STORM=on` 加 `restart_limit.storm: {limit: 3, window: 30m}`（2026-12-17，A3：lane 的命名空间里 30 分钟内 3 个 PR，不论动作和对象）；`ZOO_PARTIAL_REVERT=on` 加 `propose: {partial_revert: true}`；`ZOO_INTAKE_MERGE=on` 加 `intake.merge: {reflap_window: 15m}`（A5 第 4 步：告警消失后 15 分钟内同一告警又响，上一个事件有诊断且没修过就借用它的诊断，不调模型）；`ZOO_INTAKE_STORM=on` 加 `intake.storm: {threshold: 20, window: 2m, collect: 30s, max_per_round: 10}`（A5 第 5 步：告警风暴时先收齐再按根因优先排、每轮限量、收件箱合并重复推送），`=low` 改成 `{threshold: 3, window: 2m, collect: 30s, max_per_round: 2}`（单个场景只开 1–5 个事件，默认阈值碰不到，用它让风暴路径在真告警上跑）；`ZOO_OBS_GAP=on` 加 `observability_gap: {source: prometheus, definitions: {dir: obsgap-defs}}`（zoo 没有 SLO 定义仓库：目录为空，选择器从告警规则的 absent() 表达式读出，只出报告）；`ZOO_REVERT_REVIEW=on`（2026-12-17）往 `verify` 加 `revert_review: {settle: 3m}`（回退看守的撤销在撤销上线 6 分钟后复查；撤销没上线时——v2 白名单不放行止血，就是这种——从回退判断起 6 分钟后看修法本身，design §6.41；还有待复查的撤销时运行不算结束，仍受题目时限）。zoo 模板本来就打开了 `gate.op_precision`、`horizontal_scan`，所以对它们有意义的是关：`ZOO_OP_PRECISION` / `ZOO_HORIZONTAL_SCAN` 设 `off` 去掉那一节（键），设 `on` 时已有就不变、没有就加最小配置。其他值、或已经写了同一个键，报错。

**2026-12-15 起 `ZOO_GEN2_FIXES` 删除（设了任何值都报错）**：下面这些部分成了平台默认（design §6.35），`baseline` 写进了 `remedy.zoo.yaml` / `remedy.zoo.escalate.yaml` 的 `recent_change.baseline_markers`，runner 每次复位都提交基线标记；`revert_only_cause` 改用 **`ZOO_REVERT_ONLY_CAUSE=on`**（往 `action_policy` 加 `revert_only_cause: true`，和 `ZOO_ACTION_ALLOW` 的同一节合并；不设 / `off` 配置逐字节不变）。以下是当时的记录。

**gen2 之后的平台开关（`ZOO_GEN2_FIXES`，2026-12-14，`gen2knobs.go`）**，默认关；不设 / `off` 时渲染出的 remedy.yaml 逐字节不变、复位也和以前一样。`on` 打开全部，或逗号列出其中几个：`origin`、`stray_over_drift`、`drift_memory`（`fixes_2026_12_14` 的同名开关，design §6.24），`baseline`（`workload_spec: true` 和 `recent_change` 里的 `baseline_markers: ["Remedy-Baseline: {namespace}"]`；runner 在每次复位结束时往 gitops 仓库提交一个空提交，信息里有一行 `Remedy-Baseline: <namespace>`：复位自己的提交和重启不再是「最近的改动」）。不认识的部分、放不进去的配置（没有一行式的 `recent_change: {...}`、已经有 `fixes_2026_12_14:`）是错误。
另外四个部分只在点名时打开（`on` 仍然只是上面四个，已排的作业含义不变）：`stray_cluster`（`fixes_2026_12_14.stray_cluster`：别的 namespace 里占容量的未声明 workload、近期写过且适用于本 namespace 的集群级准入对象）、`upstream_facts`（`fixes_2026_12_14.upstream_facts` + `workload_spec: true`：目标依赖的 workload 的仓库提交与 rollout）、`resync_cause`（`fixes_2026_12_14.resync_cause`：resync 修好且对象已无漂移时 verified 含 cause、cure 记 cause_removed）。`revert_only_cause`（`fixes_2026_12_14.revert_only_cause`：提交只是原因的一部分（部分回退会撤销的改动有在诊断位置修法面外的，单容器位置上整个容器的增删也算）或只造了条件（引用的配置在仓库外被改过；2026-12-15 起开关打开时平台自己检查，要 `workload_spec: true`，动物园的配置已有）时，不回退、只出报告）。设计见 design §6.14 / §6.15 / §6.16。

**不用模型路径的开关（`ZOO_NOAI_FIXES`，2026-12-14，`noaiknobs.go`）**，默认关；不设 / `off` 时渲染出的 remedy.yaml 逐字节不变。`on` 打开全部，或逗号列出：`deploc`（加一行 `dep_localization: {source: prometheus}`：从仓库得到依赖图、从 Kubernetes API 和 Prometheus 得到每个节点的健康，找出最深的、依赖都健康的不健康 workload；不用模型、规则都不命中时出一个只出报告的结论，指向上游 workload，告警的事件记作它的症状。需要配置里有 `kube_state` 和 `workload_spec: true`，动物园的配置和队列的无模型配置都有）。每个部分只加自己的一段；不认识的部分、配置里已经有那一段都是错误。设计见 design §6.25。
每个部分在自己的 `noaiknobs_<部分>.go` 里登记；配置里各段的顺序和阶段顺序一样（diffdx、deploc）。`peerdiff` 部分随 `peer_diff` 在 2026-12-16 删除，点名会报错（design §6.34）。

**重新归档**：`zoo-queue archive 作业`：把这个作业已结束的批次的归档从各台机器上再取一遍，盖掉已有的（归档脚本改过之后，或当时某台机器关着）。控制器不用在运行；挂在别的任务批次里的任务结果在那个批次里，不单独取；某台机器连不上只记失败，其余继续。
**自己放出的集群**：这个控制器的批次刚在集群上结束，批次持有 zoo 锁的整个期间别人跑不进来，所以接着派下一个任务只需要
`handoff_probes`（默认 1，不超过 quiet_probes）次空闲探测，不用重新等完整的安静窗口。

**夜间窗口**：`night`（默认 22:00–08:00 Asia/Tokyo，可配）。`window: night` 的任务只在窗口内开始，已经在跑的允许跑出窗口；
`window: any` 随时跑。白天只剩夜间作业时，空闲的机器接 `any` 作业，没有就空转（日志里记一行原因）。

**开跑前的准备**（每个批次）：远端机器没有作业的 ref 时，控制器先把它打包送过去；不带模型的作业，zoo 配置由这个 ref 自己的
`e2e/zoo/remedy.zoo.yaml` 去掉 `ai:` 生成（`nomodel_config` 只作后备）；这个 ref 的 `deploy/alerts` 和 `e2e/zoo/cluster` 里的监控对象
（SLO 规则含 lane zoob 的副本、探测器）先装到集群上，装不上的批次不开跑。

**可靠性**：每个批次开始前 gitops 历史复位到基线 tag、经验库从 `ledger_base` 恢复，并记录 gitops 提交数；
ref 的 runner 认停止 / hold / 未跑文件时（`ZOO_STOP_FILE`），批次把所有场景交给一次运行，哪条 lane 空了就领下一个场景；
更早的 runner 按 chunk（= lane 数个场景）跑，chunk 之间检查停止标记和 hold 文件（hold 存在就等，不打断在跑的场景）。
**lane 级拉取**（ref 的 runner 认 `ZOO_FEED_FILE` 时）：批次的场景跑完后，空出来的 lane 不结束，而是等控制器往批次的
`feed` 文件追加场景 id（一行一个），空闲 lane 数写在 `idle` 文件里。控制器每轮看到有空闲 lane、`feed` 里没有未领取的行，就把
**同一个作业**（同 ref / 臂 / 集合 / env）还没跑的场景追加进去：先是这个批次里各任务的重跑，再是作业的其他待跑任务（窗口、依赖、
钉住的机器、集群资格和新任务一样检查；别的作业的场景从不追加）。被追加的任务记为在这个批次里运行（`host` = 批次所属的任务），
结果在 `results.json` 一出现就逐个场景记账，场景都有结果时任务就结束，不等批次结束。作业没有能追加的了（所有 lane 都空闲），
或有优先级更高的作业在等这个集群时，写一行 `END`，批次结束，集群让给别的作业。批次所属的任务一直到批次结束，负责留存结果
（README 一行里 `fed=` 列出追加进来的任务）。这种批次的 hold 按场景判断（`holds.txt` 记 hold 文件出现 / 消失的时刻，和场景运行时间
重叠才算），模型中断行数按场景实时统计。安全网：所有 lane 都空闲且 `max(3 分钟, 3×poll)` 没有新行时，runner 自己结束。
同一个场景 id 在一个批次里同一时间只跑一份（`results.json` 一个 id 只有一条），同一分片的另一次重复要等前一份记账后才追加。
场景无效的判据：runner 自己标的 `invalid`（资源闸门、注入失败等）、模型调用被 429 / 5xx / 超时 / 连接错误打断（模型臂）、
chunk 跑的时候 hold 文件出现过（GPU / 资源争用）、没有结果；无效的不计分，在**同一台机器同一个集群**上重跑，最多 `max_reruns` 次，
仍无效记为 `final_invalid`（任务 `incomplete`）。key 只从机器上自己的文件读进 `OPENAI_API_KEY`，不进命令行、日志、`zoo.env`，
控制器日志里形如密钥的内容会被遮掉。

**盲考**：配置里 `blind: true` 的集合只允许 `exam: true` 的作业，并且只允许一个作业用；开跑前写入 `exam-ledger.json`，
同一个集合第二次（别的作业）会被拒绝。

**记账**（`status` / `report`）：每个场景记 API 用量的 tokens in / out、调用次数、墙钟时间、尝试次数、被丢弃的重跑里花掉的 tokens，
以及这次有效运行落在夜间窗口（`night` 全在窗口内 / `day` / `mixed`）。不假设任何价格。

**指标**（`queue.yaml` 顶层 `metrics: 127.0.0.1:9469`，默认不写 = 关，什么都不监听）：控制器在这个地址上只提供 `GET /metrics`（Prometheus 文本格式，只用标准库），
内容是控制器自己看到的：机器连不上、集群在复位、自动复位、批次读不到（`status` 里的 STALE）、一轮探测拖得很长。没有认证，只绑本机或私网地址。
控制器每轮结束时把状态做成快照，抓取时渲染快照，不会和控制器抢状态；控制器卡在一轮里时 `zoo_queue_tick_running_seconds` 照样在涨。
标签只有配置里的机器名（`label`）、集群名、作业 id、任务 id 和固定的词；ssh 目标、路径、key、模型地址、探测输出的原文都不出现。
计数器（`resets_total`、`batches_total`）存在 `state.json` 的 `counts` 里，控制器重启后接着数；直方图只算这次启动以来的。

| 指标 | 类型 | 标签 | 含义 |
|---|---|---|---|
| `zoo_queue_up` | gauge | | 能抓到就是 1 |
| `zoo_queue_state_updated_timestamp_seconds` | gauge | | 状态最后一次保存（每轮结束）的时间 |
| `zoo_queue_tick_running_seconds` | gauge | | 正在进行的这一轮已经跑了多久，两轮之间为 0 |
| `zoo_queue_tick_last_duration_seconds` | gauge | `kind` | 上一轮的秒数；`full` = 完整一轮（作业、在跑的批次、探测每个空闲集群、派发），`light` = 只看在跑的批次 |
| `zoo_queue_tick_duration_seconds` | histogram | `kind` | 每一轮的秒数 |
| `zoo_queue_cluster_state` | gauge | `machine` `cluster` `state` | 当前状态为 1，其余为 0（见下） |
| `zoo_queue_cluster_free` | gauge | `machine` `cluster` | 上次探测判定可以接手（且上面没有本控制器的任务） |
| `zoo_queue_cluster_unhealthy_probes` | gauge | `machine` `cluster` | 空闲时连续判定不健康的次数（`auto_reset` 数的就是它） |
| `zoo_queue_cluster_unhealthy_run_probes` | gauge | `machine` `cluster` | 同一串空闲时不健康的探测次数，但发起自动复位时**不清零**（上面那个会清零），所以外部能看到自动复位是按几次做的决定；下一次健康或不空闲的探测（例如复位拿着 zoo 锁）归 0 |
| `zoo_queue_cluster_unhealthy_run_last_probes` | gauge | `machine` `cluster` | 上一串（已经结束的）不健康探测有几次，留到下一串结束；探测可能几秒一次（`fast_poll_seconds`），一串连同结束都可能落在两次抓取之间 |
| `zoo_queue_cluster_auto_reset_timestamp_seconds` | gauge | `machine` `cluster` | 控制器上次对这个集群发起自动复位的时间；从没有就不出 |
| `zoo_queue_cluster_api_ok` | gauge | `machine` `cluster` | 只在 `probe_details: true`：上次有回答的探测里，集群接口在那台机器上能不能答（端口转发 / docker 端口发布坏了时机器能连上、集群接口不答） |
| `zoo_queue_cluster_cleanup_leases` | gauge | `machine` `cluster` | 只在 `probe_details: true`：工作目录里还没清掉的场景清理租约（`pending-cleanup/*.json`，下次复位会清） |
| `zoo_queue_cluster_finished_pods` | gauge | `machine` `cluster` | 只在 `probe_details: true`：集群里已经结束（不是 Running / Pending）却还留着的 pod 个数；接口不答时不出 |
| `zoo_queue_cluster_probe_timestamp_seconds` | gauge | `machine` `cluster` | 上次探测的时间（不论连没连上；在跑任务的集群不探测） |
| `zoo_queue_cluster_probe_success_timestamp_seconds` | gauge | `machine` `cluster` | 上次探测拿到回答的时间 |
| `zoo_queue_cluster_probe_duration_seconds` | gauge | `machine` `cluster` | 上一轮在这个集群上花的时间（探测、修复、发起自动复位），找拖慢整轮的那台机器 |
| `zoo_queue_machine_free_memory_bytes` | gauge | `machine` | 探测报告的可用内存；没探测到就不出 |
| `zoo_queue_machine_load` | gauge | `machine` | 探测报告的负载（Linux 1 分钟、macOS 5 分钟）；没有就不出 |
| `zoo_queue_machine_probe_timestamp_seconds` | gauge | `machine` | 上面两个值来自哪次探测 |
| `zoo_queue_resets_total` | counter | `machine` `cluster` `trigger` `result` | 复位次数；`trigger`：`auto`（自动复位）、`cancel`（取消作业后）、`manual`（`zoo-queue reset`）；`result`：`success` / `failure` |
| `zoo_queue_reset_duration_seconds` | histogram | `machine` `cluster` | 复位从开始到结束的秒数 |
| `zoo_queue_batches_total` | counter | `machine` `cluster` `code` | 结束的批次，按结束码（`137` = 批次进程消失；不是数字的记 `other`） |
| `zoo_queue_task_polled_timestamp_seconds` | gauge | `job` `task` `machine` `cluster` | 在跑任务的批次最后一次读成功的时间 |
| `zoo_queue_task_stale` | gauge | `job` `task` `machine` `cluster` | 1 = 超过 `zoo_queue_stale_after_seconds` 没读到（`status` 里的 STALE） |
| `zoo_queue_stale_after_seconds` | gauge | | 判 STALE 的门槛：3 个轮询间隔，至少 3 分钟 |
| `zoo_queue_tasks` | gauge | `status` | 各状态的任务数（`pending` `running` `done` `incomplete`，另有 `cancelled` `disabled`：已取消/已停用作业中仍未开始、引擎不会再取的任务，取消优先；`pending` 只算真实待做） |
| `zoo_queue_job_scenarios` | gauge | `job` `status` | 作业的场景数：`valid` 有效、`invalid` 最终无效（重跑用完）、`remaining` 还要跑 |
| `zoo_queue_invalid_reasons` | gauge | `machine` `cluster` `class` | 状态里记下的无效尝试原因个数，按集群和类别：`integrity`（完整性检查：回不到基线）、`unclean`（复位没干净的其他原因：告警不安静、卷）、`inject`（注入失败 / 没生效）、`no_result`（没留下结果）、`other`；只出类别，不出原文；删作业时会变小，告警用 `delta`/`offset` 而不是 `increase` |

集群状态（`state`）：`free` 可以接手；`quiet` 空闲但还没安静够（`quiet_probes` / `quiet_seconds`）；`running` 本控制器的任务在上面；`stale` 任务在跑但批次读不到了；
`busy` 有 zoo runner、zoo 锁或外部驱动；`hold` 有 hold 文件；`blocked` 游离锁持有者或坏规则，批次起不来；`unhealthy` `health_cmd` 失败；`guard` 内存或负载门槛；
`unreachable` 连不上机器；`resetting` 复位已发起、还没看到结束；`unknown` 控制器启动后或自己的批次结束后还没探测过。
**复位结果怎么判定**：复位在 zoo 锁下跑。复位发起后（至少 30 秒后，避免 `zoo.sh` 还没拿到锁）第一次发现集群上没有 zoo runner 也没有 zoo 锁的探测就是复位结束：
这次探测健康（`health_cmd` 通过，或没配）= `success`，仍不健康 = `failure`；耗时 = 那次探测的时间减去发起时间，精度是一个轮询间隔。复位脚本根本起不来（比如 ssh 失败）当场记 `failure`。
`zoo-queue reset` 是另一个进程：它在 `state/resets/` 留一个记录，控制器下次探测这个集群时接手跟踪（`trigger="manual"`）；起不来的手工复位不记。

```yaml
# prometheus.yml（地址是占位）
scrape_configs:
  - job_name: zoo-queue
    scrape_interval: 30s
    static_configs:
      - targets: ["controller.example:9469"]
```

`probe_details: true`（`queue.yaml` 顶层，默认关）：空闲集群的探测多做两次只读的 kubectl（集群接口 `/readyz`、列出已结束的 pod）并数清理租约，只用来出上面三个指标，控制器的任何决定都不读它们。

告警例子：`time() - zoo_queue_state_updated_timestamp_seconds > 900`（控制器停了或卡住）、`zoo_queue_tick_running_seconds > 600`（一轮拖太久，
再看 `zoo_queue_cluster_probe_duration_seconds` 是哪台）、`max_over_time(zoo_queue_cluster_state{state="unreachable"}[15m]) == 1`、`zoo_queue_task_stale == 1`、
`increase(zoo_queue_resets_total{result="failure"}[1h]) > 0`。

`stop`：只写停止标记；批次是分离的进程，在当前 chunk 结束后自己停下，不会在场景中间被杀，集群留在干净状态
（下一次 run 会复位）；控制器在批次都结束后退出。`stop -no-wait` 立即退出，之后 `start` 会接着管这些批次。
暂停的任务保留进度，在原机器上继续。

**代码版本（`ref`）**：有 `ref` 的作业在机器上用 `wt_dir`（默认 `~/zoo-queue-wt`）下的一个分离 worktree（从该机器的 `repo` 取对象，缺的 ref 从 `origin` 拉），
`zoo.sh` 就从这个 worktree 编译（runner 和 remedy 编到各集群自己的 `bin/`）。**一台机器同一时间只跑一个 ref**：这台机器上已有别的 ref 的任务在跑时，
不会再接另一个 ref 的任务（同一个 ref 的第二个集群可以加入）。机器配置里 `shared_refs: true` 表示这台机器的各集群互相独立（每个集群有自己的 `bin/` 和 Go 缓存），可以同时跑不同的 ref。

**结果留存**：每个批次结束后，小文件（`results.json`、每个场景的 `incidents.json`、`timeline.jsonl`、`remedy.log`、`prs/` 等，不含 `state/` 和 TSDB；例外：每个场景的 `state/ai-runs/*.json`，即 AI 运行记录，也被留存）被拉到控制器的
`state/results/<task>/aN/`，并在 `state/results/README.md` 追加一行：作业、任务、尝试号、机器/集群、集合、臂、请求的 ref、批次 meta（gitops 提交数、实际代码 sha）。

**批次开头的清理**：gitops 复位时删掉 `remedy/*` 分支，同时把 `.git/remedy-prs/*/*.json` 里「分支已不存在」的 PR 元数据也删掉（否则旧的元数据会让同一对象的后续提案报 `pr-open`）；
只在批次开始、集群归队列且没有场景在跑时做，删掉的清单写在批次目录的 `pr-meta-removed.txt`（随结果一起留存）。

**证据追踪**（`ai.evidence_trace`，默认开）：每个 AI 运行记录（`state/ai-runs/*.json`）带 `context_docs`（进入提示词的每份上下文文档的名字、字符数、是否带截断标记；只记名字和长度，不记内容）、
`prompt_labels`（提示词里告警标签的个数）、`cited_docs`（模型回复里提到的文档名：按文档名或文档里稳定的开头短语做确定性字符串匹配，匹配到名字即算引用，不代表推理正确）。
纯记录，提示词逐字节不变。`e2e/zoo/evidence_report.py <结果目录> [...]` 按场景列出每次诊断的文档、引用与结论类别，并给出「给了但从未被引用」和「被引用但从未给过」（模型编造或写错的名字）两列。

**集群完整性（默认开，`ZOO_INTEGRITY=off` 关；换代码版本时基线重取，`up`/`rebuild` 删旧基线；`runner -integrity-baseline` / `-integrity-check`）**：干净门和干净印记只看一个泳道的命名空间；能用人所用工具的 agent 还能改监控栈和告警规则、Chaos Mesh、另一个泳道、集群级对象（RBAC、CRD、准入 webhook、存储类）和节点（污点、标签），泳道复位撤不掉这些。清单给约 330 个对象各算一个指纹（kind/命名空间/名字 → 规范化内容的哈希：不含 status、服务器填的字段、节点注解，绝不含 Secret、Pod、事件；泳道命名空间留给它自己的门），基线存在 `<work>/cluster-integrity.json`；检查列出新增、消失、改变的对象。`ZOO_INTEGRITY=on` 时复位的门也要求它通过（还没有基线：当时的集群状态成为基线，日志里会写明）。`-integrity-baseline` 在确认集群干净时手工写基线，`-integrity-check` 打印差异（有差异退出码 1）。实测（空闲集群）：基线后 60 秒 0 处差异，5 处破坏全部发现，一次检查 4–6 秒。还没覆盖：节点级状态（防火墙规则、cgroup 限制、内核参数）。
