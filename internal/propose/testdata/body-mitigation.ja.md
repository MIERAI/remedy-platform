# [remedy] 止血 storefront-prod/api: コンテナのリソースを調整(limits.memory 256Mi)

## 何が起きたか

- 症状:可用性 SLO のエラーバジェットが速く減っている — api 容器反复 OOMKilled(最近 1 小时 6 次)
- 対象:`api`(namespace `storefront-prod`)
- 開始時刻:2026-12-15 10:00 UTC
- インシデント:`inc-1`、提案:`mitigation-set-resources/api/230ce1a9`

## なぜ先に止血するのか

**これは止血であって、根本原因の修正ではない。** まずサービスを戻し、それから根本原因を調べる(SRE のやり方: 先に止血、後で根治)。merge・反映してもインシデントは閉じず、仕組みは続けて根本原因に取り組む。

- 診断した原因:内存上限 64Mi 比稳定时的用量(约 62Mi)只高一点,流量高峰时超出被 OOMKilled(分類 `memory_leak`、根本原因を直す層 L3 コード)
- 診断:AI モデル `claude-opus-5-5`、確信度 0.82(AI が出した証拠はすべて仕組みがクエリを投げ直して再確認し、合わない仮説は捨てている)

| 証拠 | 値 | 窓 | ソース | クエリ | 時刻 |
|---|---|---|---|---|---|
| oom_kills_1h | 6 | 1h | prometheus | `sum(increase(kube_pod_container_status_restarts_total{namespace="storefront-prod",container="api"}[1h]))` | 2026-12-15 10:00 UTC |
| working_set_over_limit | 0.98 | — | prometheus | `max(container_memory_working_set_bytes{namespace="storefront-prod",container="api"}) / max(kube_pod_container_resource_limits{namespace="storefront-prod",container="api",resource="memory"})` | 2026-12-15 10:00 UTC |

## 変更

コンテナのリソースを調整(limits.memory 256Mi)

変えるのはこの環境だけ。修正プラグインが行うのは許可リストにある止血操作(イメージのロールバック / レプリカ追加 / メモリ上限の引き上げ)だけで、値には上限と下限がある。

## merge 後にどう「止血できた」と確かめるか

- クエリ(prometheus):`sum(increase(kube_pod_container_status_restarts_total{namespace="storefront-prod",pod=~"api-.*"}[10m])) or vector(0)`
- 期待:`== 0` が 15m 続くこと。期限:反映後 2h 以内
- 達したら →「止血」(mitigated)と記録し、**「直った」とは決して記録しない**。インシデントは根本原因へ進む: 仕組みが元の診断どおりに根本の直し方を出す。根本原因がコード(L3)にあるときは報告を出して人に渡す
- 期限内に達しなければ →「止血が効かなかった」と記録し、今回の結果を添えて診断し直す(反映の時刻が合っていても、反映が原因とは限らない)

この PR を close して止血しない選択もできる。却下の理由は記録され、インシデントはそのまま根本原因の対応に進む。

---
remedy-platform が生成しました。自動でマージされることはありません。
