# 场景草稿 / 留出集（held-out）

参照 [ITBench](https://github.com/itbench-hub/ITBench) 的 SRE 故障库（`library/faults/*.yaml`，2026-12-01 读取）改写到 storefront
上的 19 个场景。格式和 `../` 的正式场景相同，多了 `source`（ITBench 出处）和 `caveat`（k3d / OrbStack 上的限制）。

**2026-12-02 起 18 个移到 `../heldout/`，作为留出集**：`zoo-runner -set heldout`（`ZOO_SET=heldout zoo.sh run`），每晚和正式
场景分开跑、分开记分；**不拿它们调平台**（调了就不是留出集了）。为了能跑补的东西：runner 复位时删掉 namespace 里的
ResourceQuota / HPA / NetworkPolicy（d01 / d14 / d15 的安全网）；d14 发压 → `exclusive`。期望（expect）保持草稿时写的
「今天应该是什么」，有的写的是平台还做不到的修法（`manual` / `rollback`），分数里就会显示这个缺口。

留在这里、不跑的：

| 草稿 | 原因 |
|---|---|
| d17-image-wrong-arch | 只在 arm64 主机上成立，而 OrbStack 开着 Rosetta 时 amd64 镜像可能直接能跑（故障不出现）；zoo.sh 也没编 `-amd64` 镜像。要启用先确认 Rosetta 关闭时的表现 |

没有改写的 ITBench 故障（和原因）：

| ITBench 故障 | 原因 |
|---|---|
| istio 三项（disabled ambient / strict mTLS / gateway authorization policy） | zoo 没有服务网格；装 Istio 超出 8 GiB 上限的余量 |
| degraded-etcd-database-storage、kubernetes-api-server-request-surge | 打的是集群控制面：k3d 的控制面和监控、remedy 读的 Prometheus 在同一个节点上，会把测量本身打坏 |
| cordoned-kubernetes-worker-node | 单节点集群：cordon 唯一的节点会让包括 Prometheus 在内的所有新 pod 无法调度（可以做，但要先加一个 agent 节点） |
| priority-kubernetes-workload-priority-preemption | 要把节点资源占满才会抢占，和内存上限冲突 |
| historical-context-lacking / missing-resource-limits kyverno policy | 需要 Kyverno；是准入策略的场景，不是运行时故障 |
| opentelemetry-demo-feature-flag、valkey-workload-changed-password | 专属于 OpenTelemetry demo 应用；storefront 的对应物见 d07（密码）、`09-bad-deploy-500s`（故障开关） |
| deleted-kubernetes-service | 和 d04/d05 同类（Service 层断开），留一个就够 |
| nonexistent image / env variable / container resources / unassigned limits | 正式场景已覆盖（01 / 02 / 04） |

ITBench 的场景（`archive/scenarios/*`）是这些故障在 OpenTelemetry demo / hotel reservation 上的组合；这里只取故障机制。
