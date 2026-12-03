# [remedy] inventory.adjust-stock: 把 同时抢 改成 是

## 发生了什么

- 症状:延迟的 SLO 错误预算消耗过快 — 写入 p99 80ms → 2s(限时抢购)
- 对象:`inventory.adjust-stock`(namespace `storefront`)
- 开始时间:2026-12-15 09:12 UTC
- 事件:`inc-20261215-0003`,提案:`hotspot/inventory.adjust-stock/5d9587b5`

## 为什么是这个原因(证据)

原因:同一行被大量并发更新,请求在等行锁(热点)

| 证据 | 值 | 窗口 | 来源 | 查询 | 时间 |
|---|---|---|---|---|---|
| top3_share | 0.93 | 1h | prometheus | `max_over_time(factory_hotkey_top_share{api="inventory.adjust-stock",top="3"}[1h])` | 2026-12-15 10:00 UTC |
| window_full | 5210 | — | prometheus | `factory_hotkey_window_writes{api="inventory.adjust-stock"}` | 2026-12-15 10:00 UTC |
| cpu_ratio | 0.31 | — | prometheus | `rate(container_cpu_usage_seconds_total{pod=~"inventory-.*"}[5m]) / on() kube_pod_container_resource_limits{resource="cpu"}` | 2026-12-15 10:00 UTC |

诊断:规则 `hotspot-row-lock`(确定性的规则,没有用 AI)。

## 为什么修在这一层(排除了哪些修法)

修复层:**L2 规格(设计书)**。原因是规格(设计书)里的假设和实际不符。改规格之后,工厂重新生成实现和测试,这个 API 以后一直受益;能修在 L2 的不修在 L1。

改动:把 同时抢 改成 是

> AdjustStock 的设计书: 同时抢 改成 是

排除的修法:

- `L1-scale-out` — 加副本 / 加资源(L1):瓶颈不在 CPU 和内存,加机器不会变快,还会把问题藏起来

## 合并后怎么确认修好了

- 查询(prometheus):`histogram_quantile(0.99, rate(factory_hotkey_write_seconds_bucket{api="inventory.adjust-stock"}[1h]))`
- 期望:`< 0.5`,并且连续保持 1h
- 期限:上线后 7d 以内。期限内没有达到 → 记为「修法无效」,带着这次的结果重新诊断

---
由 remedy-platform 生成。永远不会自动合并。
