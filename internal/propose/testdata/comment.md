**证据更新**(2026-12-15 12:00 UTC,事件 `inc-20261215-0003`):症状又出现了,同一个提案的 PR 还开着,所以没有再开新的 PR。

| 证据 | 值 | 窗口 | 来源 | 查询 | 时间 |
|---|---|---|---|---|---|
| top3_share | 0.93 | 1h | prometheus | `max_over_time(factory_hotkey_top_share{api="inventory.adjust-stock",top="3"}[1h])` | 2026-12-15 10:00 UTC |
| window_full | 5210 | — | prometheus | `factory_hotkey_window_writes{api="inventory.adjust-stock"}` | 2026-12-15 10:00 UTC |
| cpu_ratio | 0.31 | — | prometheus | `rate(container_cpu_usage_seconds_total{pod=~"inventory-.*"}[5m]) / on() kube_pod_container_resource_limits{resource="cpu"}` | 2026-12-15 10:00 UTC |

---
由 remedy-platform 生成。永远不会自动合并。
