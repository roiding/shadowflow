# Analytics 修复：F01 / F02 / F11（2026-11-14）

基线 `fc9dd6c`，当前工作树未提交。范围限于 analytics、revision、交易日历及相关测试和导出接线；未提交、未推送、未写生产。当前仍只有未复权价格变化，**没有完成复权收益计算**。

## F02：真实交易日、缺分钟日和 unsealed 目标

- analytics 通过 `Store.WithAnalyticsCalendar(*tradingcalendar.Calendar)` 使用显式交易所日历。没有日历或 `valid_through` 为空时，日期派生特征和标签不生成；日历即使相对今天已过期，也仍可显式重算仍在 `Covers(date)` 范围内的历史日期。raw 归档不受阻。`Covers(date)` 必须同时满足已导入年度与 `valid_through`，缺失的中间年份不能因两端已有日历而退化为工作日。新下载和内置文件保存 `covered_years`，刷新保留已有年份并优先补当前年度缺口；旧格式兼容已列调整年份及有效终止年份，不推断两者之间的空白年。新格式仅延长 `valid_through` 不会增加覆盖年度。
- horizon 是信号日后的第 N 个交易所交易日，不再按已封存 revision 的顺序计数。中间交易日缺归档时不把目标滑到后一天；`target_date` 始终是该 horizon 的真实日历日期。
- 如果目标日已封存，普通读取用 cheap generation 校验：同一个只读事务中要求 live manifest 的 `status='complete'`，且 `updated_at` 与 revision 保存的 `manifest_json.updated_at` 相等。Store 的 raw 写入在事务内刷新 manifest timestamp；因此 dirty 或 superseded target 不会被当作旧 sealed revision 重放，也不必在每个 GET 扫描全日 raw 并重算 hash。绕过 Store 直接改 raw SQL 不在保证范围，必须重新封存。
- 路径按真实交易日读取日 K；缺失的日 K 不贡献极值，`path_close_days` 是实际有日 K 的路径日数（含目标日），小于 horizon 即路径不完整。
- 如果目标日有日 K、manifest 为 `incomplete`，但没有封存 revision，则生成精确目标日的诊断行：
  - `target_revision_id=''`
  - `label_status='unqualified_raw_close_unsealed_target'`
  - `return_rate` 使用目标日 raw daily close
  - `path_close_days=0`
  - `max_favorable_return=0`、`max_adverse_return=0`

  这两个极值 0 表示**未计算/不可用**，不是“无波动”，也不是盘中可成交的止损止盈收益。目标日连日 K 都没有时不出行。表主键包含非空 `target_revision_id`，但该列当前没有外键约束，因此空字符串在该 schema 下可存；没有放宽 FK 或删除约束。
- 滚动特征只在连续交易日链上计算。缺 archived trading day 时，5/10/20/60 日分位数为 NULL，`rank_change_1` 与 `money_acceleration` 为 0，连续资金流入天数在缺口处截断。
- `daily_feature_set.source_revisions_json` 是特征实际使用日期的冻结 ref 列表：最多 60 个 current sealed revision，按日期倒序；必须在真实交易日上连续，缺档后的更早日期不会为了凑满 60 条而追加。每个 ref 包含 `revision_id`、`trade_date`、`revision_no`、`previous_revision`、`content_sha256`、`created_at`。unsealed target 不会进入这个列表。
- `daily_feature_set.calendar_window_json` 独立保存最多 60 个倒序真实交易日，首项为 signal 日，包含没有归档的预期日期，直到日历覆盖边界。`DailyFeatureSet.CalendarWindow` 读取为 `calendar_window`。exporter 可用它逐日验证 source refs，而不自行推断 weekday；迁移给旧行写入空数组，旧/空 window 不得冒充已验证日历窗口。
- 版本升为 `daily-features-v2` 和 `future-returns-unadjusted-v2`。同内容重封存时若 analytics 版本过期会重建，但不生成新 revision。

## F01：未复权标签隔离

当前没有任何公司行动账本、复权因子或算法，因此没有 `qualified` 标签，也不能把 raw close price change 改名为复权收益。

- `FutureReturnLabel` 增加 `label_status` 和 `path_close_days`，数据库 migration 增加同名列。
- Store 写入的新标签状态仅为 `unqualified_raw_close` 或 `unqualified_raw_close_unsealed_target`；代码不接受生产写入 `qualified`，该值留给未来公司行动契约。
- 旧标签 migration 将旧行复制到独立的 `future_return_label_legacy` 证据表，再从容忍旧行写回的主键表移除，避免之后相同主键 upsert 覆盖证据。原 `return_rate`、日期、revision、label version 等值保持不变。migration 无论是否存在旧行或 feature 版本状态都会完成列检查、证据表创建和 marker，不删除证据。
- 正常 Store 读取排除 legacy；`FutureReturnLabelsByStatus(..., "legacy_unqualified")` 可显式检查旧证据，`FutureReturnLabelsByStatus(..., "")` 在同一只读快照中按日期/horizon 合并当前表和 legacy 表，供 HTTP 先取全量再自行过滤。legacy 行不要求 target revision 仍为 current，否则会丢失历史证据。
- 主代理的 HTTP 默认 `label_status='qualified'`，所以当前默认应为空；`?include_unqualified=true` 才返回 raw/unsealed 诊断行，meta 声明未复权、仅日收盘路径极值、缺少公司行动，并把 `training_ready` 设为 false。Python 导出同样默认排除 unqualified；显式 opt-in 时保留状态字段并在 manifest 标记诊断口径。
- 这是一项隔离修复，不满足原审计报告中的合格收益标签要求。分红、送转、配股等仍未处理；`max_favorable_return` / `max_adverse_return` 也仍只是日收盘路径极值，不能当成盘中止盈止损可达值。

## F11：immutable revision 身份

- 同一天 raw 内容变化时新增 `revision_no+1`，`previous_revision_id` 指向旧行。若调用方复用 current revision ID，生成 `<id>-r<no+1>` 后继；旧 revision 的 hash、manifest 和创建时间不再原地覆盖。已有 ID 与不同内容冲突时拒绝封存。
- 内容未变时保持 revision identity，只允许刷新 manifest evidence 或重建缺失/过期 analytics。
- `hashArchiveData` 纳入 `stock_kline_quality` 的 `market,code,parser_version,validation_status,source_volume_shares_json,corrections_json`，排序后哈希，排除 `observed_at`。
- raw 表仍每日仅保存一份，因此旧 revision 没有可重放数据。四个 revision raw API 在同一只读事务中完成身份解析、cheap generation 校验和数据读取。未知 ID 返回 `ErrNotFound`/HTTP 404；已知但 superseded、manifest 不完整或 generation 过期的 current revision 返回 `repository.ErrRevisionUnavailable`，主代理映射 HTTP 409 `revision_not_materialized`。revision metadata 和 labels 查询仍可读取。
- `RebuildAnalytics` 将 read/校验/生成放入同一写事务，并在 cheap generation 检查后执行全量 content hash 校验；superseded/dirty revision 拒绝重建。seal 同样保留全量 hash。label target 读取使用 cheap generation，不扫描全量 raw。
- 标签在 signal revision 与 horizon 范围内替换；legacy 证据仅在独立表，不能被重建覆盖。不能将今天的 raw 表内容宣称为旧 revision 的快照。

## 迁移和运维边界

1. Open 幂等执行 `migrateAnalyticsCalendarWindow` 与 `migrateAnalyticsLabelSemantics`。前者安全补 `calendar_window_json` 并写空数组，后者补状态列并把旧 `label_version` 行转存到独立证据表；二者只处理 schema/证据，不以 feature 版本决定是否跳过 marker。Open 不会偷偷全库重算。
2. 主入口需要在首次封存前调用 `store.WithAnalyticsCalendar(calendar)`。生产启动不应隐式执行昂贵全库 analytics；需要显式运维任务调用 `RebuildCalendarDerivedAnalytics(ctx)`。该动作尚未执行。
3. 当前工作树中存在其他代理对 `store.go`、`server.go`、OpenAPI、`repository.go` 类型和 export 脚本的并行修改；本文件描述的是这些接线合在一起后的预期契约，不代表已部署或生产数据已修复。
4. 旧日期若不在日历明确覆盖范围内，必须扩展/加载对应年度官方日历后再显式重算。不能仅补 `valid_through` 或使用工作日 fallback。
5. Python 导出验证 feature freshness 时，应先按 `calendar_window` 确认每行从 signal 向后连续到首个缺档，再逐个匹配实际 `source_revisions`；不得用 weekday 自行推导。应校验每个 `(trade_date, revision_id, content_sha256)` 仍指向 current revision、manifest generation 未过期。缺档补齐后若 feature 未重算，window/source refs 会落后，应排除或走显式 legacy 诊断路径。

## 验证

- 已运行并通过：`go test ./internal/repository/sqlite ./internal/tradingcalendar -count=1`。
- 已运行并通过：`go test ./internal/repository/... ./internal/tradingcalendar/... -run '^$' -count=1` 与对应包的 `go vet`。
- 覆盖真实交易日/节假日、缺 minute target、unsealed 精确日期与空 revision、缺路径日、calendar window、legacy 迁移/隔离、空状态全量读取、旧 revision 拒绝、generation 过期、同内容重封和 kline quality hash。
