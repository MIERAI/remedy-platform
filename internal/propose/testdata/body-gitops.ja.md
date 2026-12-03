# [remedy] storefront-prod/api: コンテナ worker のリソースを調整(limits.memory 40Mi)

## 何が起きたか

- 症状:可用性 SLO のエラーバジェットが速く減っている — api 容器反复 OOMKilled(最近 1 小时 6 次)
- 対象:`api`(namespace `storefront-prod`)
- 開始時刻:2026-12-15 10:00 UTC
- インシデント:`inc-20261203-0001`、提案:`resource_limit_misconfiguration/api/3b2fa29b`

## なぜこの原因なのか(証拠)

原因:内存上限 64Mi 比稳定时的用量(约 62Mi)只高一点,流量高峰时超出被 OOMKilled

| 証拠 | 値 | 窓 | ソース | クエリ | 時刻 |
|---|---|---|---|---|---|
| oom_kills_1h | 6 | 1h | prometheus | `sum(increase(kube_pod_container_status_restarts_total{namespace="storefront-prod",container="api"}[1h]))` | 2026-12-15 10:00 UTC |
| working_set_over_limit | 0.98 | — | prometheus | `max(container_memory_working_set_bytes{namespace="storefront-prod",container="api"}) / max(kube_pod_container_resource_limits{namespace="storefront-prod",container="api",resource="memory"})` | 2026-12-15 10:00 UTC |

診断:AI モデル `claude-opus-5-5`、確信度 0.82(AI が出した証拠はすべて仕組みがクエリを投げ直して再確認し、合わない仮説は捨てている)。

## なぜこの層で直すのか(外した直し方)

修正する層:**L1 リソースと設定**。原因はリソースか設定にあり、仕様そのものは正しい。設定で直すので、影響はこのサービスだけ。

変更:コンテナ worker のリソースを調整(limits.memory 40Mi)

外した直し方:

- `L1-scale-out` — レプリカ / リソースを増やす(L1):ボトルネックは CPU やメモリではない。増やしても速くならず、問題を隠すだけ
- `memory_leak: usage is flat`

## merge 後にどう「直った」と確かめるか

- クエリ(prometheus):`sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[3m])) or vector(0)`
- 期待:`== 0`、それが 2m 続くこと
- 期限:反映後 12m 以内。期限内に達しなければ →「直し方が効かなかった」と記録し、今回の結果を添えて診断し直す

## 前に却下されている

同じ提案が 2026-12-15 10:00 UTC に却下された。理由:「r」。その後、証拠がはっきり変わった(±20% 超)ので出し直した。理由がまだ成り立つなら、理由を書いて close してほしい。

---
remedy-platform が生成しました。自動でマージされることはありません。
