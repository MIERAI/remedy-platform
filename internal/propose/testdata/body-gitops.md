# [remedy] storefront-prod/api: 调整容器 api 的资源(limits.memory 128Mi)

## 发生了什么

- 症状:可用性的 SLO 错误预算消耗过快 — api 容器反复 OOMKilled(最近 1 小时 6 次)
- 对象:`api`(namespace `storefront-prod`)
- 开始时间:2026-12-15 10:00 UTC
- 事件:`inc-20261201-0007`,提案:`memory_leak/api/5d13d6f7`

## 为什么是这个原因(证据)

原因:工作集每小时稳定增长约 3Mi,直到碰到 64Mi 的上限被 OOMKilled(疑似泄漏);先调大上限止血

| 证据 | 值 | 窗口 | 来源 | 查询 | 时间 |
|---|---|---|---|---|---|
| oom_kills_1h | 6 | 1h | prometheus | `sum(increase(kube_pod_container_status_restarts_total{namespace="storefront-prod",container="api"}[1h]))` | 2026-12-15 10:00 UTC |
| working_set_over_limit | 0.98 | — | prometheus | `max(container_memory_working_set_bytes{namespace="storefront-prod",container="api"}) / max(kube_pod_container_resource_limits{namespace="storefront-prod",container="api",resource="memory"})` | 2026-12-15 10:00 UTC |

诊断:AI 模型 `claude-opus-5-5`,置信度 0.82(AI 给的每条证据都由平台重新查询复核,对不上的假设作废)。

## 为什么修在这一层(排除了哪些修法)

修复层:**L1 资源与配置**。原因在资源或配置,规格本身没有问题;修在配置里,只影响这一个服务。

改动:调整容器 api 的资源(limits.memory 128Mi)

> storefront 的 prod 环境: Deployment/api 容器 api: limits.memory 64Mi → 128Mi(写在 storefront/overlays/prod/patch-api.yaml;只改这个环境,base 和其他环境不变)

排除的修法:

- `L2-spec` — 改规格(L2):规格没有问题

## 合并后怎么确认修好了

- 查询(prometheus):`sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",container="api"}[1h]))`
- 期望:`== 0`,并且连续保持 24h
- 原因信号(prometheus):`deriv(container_memory_working_set_bytes{namespace="$namespace",container="api"}[6h])`,期望 `< 1000`。症状消失但原因信号还在 → 记为「止血」,重新诊断
- **这个修法只是止血**(例如调大内存上限给泄漏争取时间):最好的结果是「止血」,不会记为「修好」;症状稳定后会重新诊断根因
- 期限:上线后 3d 以内。期限内没有达到 → 记为「修法无效」,带着这次的结果重新诊断

---
由 remedy-platform 生成。永远不会自动合并。
