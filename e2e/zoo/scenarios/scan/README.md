# 横向扫描的验证题(`ZOO_SET=scan`)

不进每晚的主集合: 只在改了横向扫描(design §6.9, `internal/scan`)之后手动跑。

- `01-memory-limit-twins`: 同一次提交把 worker(会 OOM)和 api(潜在: 低于下限、接近峰值)的内存上限都压低。
  worker 的修法确认之后, 扫描应当找出 api, web / postgres / report 不应当出现在发现里。
