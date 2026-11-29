# 板块成分关系修复（F05 / F09）— 2026-11-14

范围：功能审计报告 2026-11-14 的 F05（成分同步失败不可见、空变更列表歧义）与 F09（实时成分接口被用于回补历史 tradeDate）。不含训练模型，不引入付费数据源。

## F09 — 禁止用实时成分回填历史

- `collector/relations.go`：`CollectStockBoardRelations` 的观察日只取可注入时钟的上海当天，拒绝与观察日不同的请求日期。过去日期不能借实时接口伪造历史，未来日期同样拒绝；拒绝发生在写入任何运行记录或 stage 行之前。有效 `effective_date` 因此恒等于真实观察日，`relationsAsOf` 的 `effective_date<=as_of` 过滤不会混入更晚观察。
- 采集开始后若上海日期跨过午夜，发布前会再次校验观察日；不一致时保留既有关系、丢弃本轮 stage，并把运行记为 `failed` 且错误包含 `completed on <次日>`，避免把次日实时成员写到前日。
- 2026-11-15 按用户要求取消早晨 `08:20` / `09:15` 和每日4次限制。每天 `07:00` 开始一个持久化任务，失败后冷却30分钟；交易日允许在盘前（09:30前）、午休（11:30至13:00）、收盘后（15:00至午夜）执行，非交易日全天视为休盘。单次45分钟上限会被下一次开盘或午夜截短；到期重试遇交易时段移到11:30或15:00。任务日期仍必须等于实际上海日期。
- 每个实际观察日只有一个 `YYYY-MM-DD:relations:daily` 任务键，旧 `07:00/07:30/08:00` 多邀请任务会被标为过期并跳过。48次上限可容纳全天30分钟冷却间隔，不再因早晨失败阻止午休/晚上重试。任一成功后当天停止，领取和成功状态查询失败不会发出采集请求。`SumJobAttempts` 保留为已有统计查询，不再作为成分采集的每日4次拦截器。

## 2026-11-15：按板块续传

- 实际方向原本就是 `FetchBoardCatalog` → `FetchBoardConstituents`。此次调整为先完整取得两类目录，再开始成分请求；概念目录失败时不提前请求行业成分。目录和成员均按代码稳定分页，不逐股查询所属板块。
- `relation_scan_checkpoint` 保存当天目录摘要和尝试所有者，`relation_board_checkpoint` 保存目录、完成标记、行数与观察时间，`relation_checkpoint_member` 保存已完成板块的成员。一个板块的成员与完成标记在同一事务提交。失败只清本次发布 stage，完整板块进度独立保留，SQLite 重启/租约恢复不删除。
- 重试会重新核对两类完整目录。仅同一天、同一目录和同一解析契约的完成板块可以复用；目录变化时清理旧检查点。未完成板块重新从第一页读取，不把半页/半板块当成完整结果。分页 total 改变或实际原始行数与 total 不符时拒绝结果；供应商已知重复行按原始行数核对，成员再去重。
- 成分串行请求，板块之间间隔1秒。失败不做采集层400毫秒级反复请求，交给持续调度冷却后再试；底层适配器仍有自己的传输失败处理，不能将逻辑读取数等同物理 HTTP 次数。
- 只有所有目录板块已完成，才从检查点物化本次 stage，再原子发布基线/增删事件/当前态并清理检查点。完整结果的总量异常收缩会拒绝发布并清理被拒绝的检查点，以便下一次重新抓取；数据库暂时无法发布则保留已完成结果。
- 检查点由一个仍有效的采集尝试持有；另一运行不能覆盖其进度，已过期所有者不能覆盖接手后的结果。跨午夜不继续前一天检查点，新的观察日及维护会清理旧临时数据。
- 同日不同时间完成的板块分别保存观察时间；断点续传保证可恢复的进度，不保证东财可访问，也不提供全市场同一秒的一致快照。已发布成员的 `detected_at` 保留板块观察时间。

## F05 — 同步状态与新鲜度可见

新增 repository 方法（仅 relation 部分）：

- `LastSuccessfulRelationSync(ctx, asOf)`：`status='success' AND trade_date<=asOf` 的最新一条；时点新鲜度唯一真值，绝不变相借用更晚成功。新鲜度只在 `last_success.trade_date == asOf` 时为 `current`，更早一律 `stale`。
- `LastFailedRelationSyncRun(ctx, asOf)`：`status IN ('failed','partial') AND trade_date<=asOf` 的最新一条。
- `LastRelationSyncRun(ctx, asOf)`：`trade_date<=asOf` 的最新一条（任意状态）。
- `LastRelationSyncRunForDate(ctx, tradeDate)` / `LastFailedRelationSyncRunForDate(ctx, tradeDate)`：单日最新运行和最新失败/partial 的定向单行查询，不受运行次数窗口截断。
- `RecentRelationSyncRuns(ctx, asOf, limit)`：`trade_date<=asOf` 最新 N 条，供前端最近运行摘要。

除明确的面板摘要外均为定向查询；changes 的成功真值使用 `HasSuccessfulRelationSync(tradeDate)`，不依赖运行列表窗口，同日成功后即使出现超过 10 次失败也不会误判为无成功。

新增 API（`backend/internal/api/relations.go`，方法挂在 `*Server` 上）：

### `GET /api/v1/relations/status?as_of=YYYY-MM-DD`

- `data.last_success` / `data.last_run` / `data.recent_runs`（最新 5 条）：现有 `RelationSyncRun` JSON 结构。
- `data.checkpoint`：存在未发布进度时返回 `trade_date,catalog_sha256,total_boards,completed_boards,relation_count,first_observed_at?,last_observed_at?,updated_at`；成功发布后省略。进度不改变 last_success 或 freshness。
- `meta.freshness`：`no_data`（截至 as_of 从未成功）| `current`（`last_success.trade_date == as_of`）| `stale`（最后成功早于 as_of，成分按旧截面显示，可能缺变动）。
- `meta.last_success_trade_date`、`meta.last_success_finished_at`、`meta.stale_trading_days`、`meta.stale_trading_days_available`、`meta.last_run_trade_date`、`meta.last_run_status`、`meta.last_failure{trade_date,error_code,error_message,finished_at}`。
- 滞后交易日数只有在区间内**每一天**都有真实日历覆盖时才是数字；`nil` calendar、任一端点或中间任一日缺失年份覆盖时为 `stale_trading_days=null, stale_trading_days_available=false`，绝不把缺失日历降级为每天都是交易日。

### `GET /api/v1/relations/changes?trade_date=YYYY-MM-DD`（替换原 handler）

- `data` 与原来一致（变更数组）。
- `meta.sync_status`：`success` | `running` | `failed` | `no_run`。成功状态由定向真值查询决定，不受运行列表截断；该日已有任意成功观察时优先表示 `success`，后续同日的失败重试不抹掉已确认数据，但仍通过 `last_failure` 展示。当日从未成功且最新运行正在执行为 `running`；failed/partial 归入 `failed`；skipped 或无运行归入 `no_run`，不产生契约外枚举。
- `meta.data_status`：`no_changes`（成功且空 → 真无变化）| `changes` | `unknown`（失败或无运行 → 空列表不可作依据）。
- `meta.last_attempt`：该日按 `started_at DESC` 的最新尝试 `{trade_date,status,error_code,error_message,finished_at?}`，用于区分“最近一次尝试失败”和“当日是否有成功扫描”，并显示该次尝试自身的失败原因。
- `meta.has_successful_scan`：该日是否已有成功观测。为 `true` 时，同日后续失败不会把 changes 完整性降为 unknown；`sync_status=success`、`data_status=no_changes/changes` 仍可继续使用，同时用 `last_failure` 保留失败原因。
- `meta.last_failure`（存在实际失败/partial 时）、`meta.freshness`、`meta.last_success_trade_date`、`meta.stale_trading_days`、`meta.stale_trading_days_available`。
- 失败原因使用该日实际失败的运行，不会把 latest 的 running 行强转成 failed。
- 读取顺序是 freshness/成功真值/最近尝试/最近失败先于 changes；若同步发布恰好发生在两次读取之间，响应可能保守地结合旧运行状态与新变更列表，不会把发布前空列表确定标成“已确认无变化”。单次 API 响应不承诺跨多表 snapshot isolation，发布后下一次请求会收敛。

### 辅助：`RelationFreshnessMeta(ctx, asOf)`

导出方法，供 `server.go` 的 `stockBoards` / `boardStocks` 在 Meta 里合并同一组新鲜度字段。整合点（主代理执行）：

```go
// stockBoards / boardStocks 内，构造 Meta 前：
freshness, err := s.RelationFreshnessMeta(r.Context(), asOf)
if err != nil { s.internalError(w, err); return }
// 然后 Meta map 并入 freshness 的键值（as_of/freshness/last_success_trade_date/last_success_finished_at/stale_trading_days）。
```

## 路由挂载（主代理执行，server.go 两行）

```go
r.Get("/relations/status", server.relationSyncStatus)
r.Get("/relations/changes", server.relationChangesWithStatus) // 替换 server.relationChanges
```

路由和成分响应新鲜度已接入 `server.go`；OpenAPI 与生成的 `schema.d.ts` 已同步，前端 `api/relations.ts` 直接引用生成契约。

生成契约时至少覆盖：

- `RelationSyncRun`：`run_id, trade_date, status(running|success|partial|failed|skipped), board_count, relation_count, added_count, removed_count, baseline_built, started_at, finished_at?, duration_ms, error_code, error_message`。
- `RelationSyncStatus`：`last_success?, last_run?, recent_runs[], checkpoint?`。
- `RelationFreshnessMeta`：`as_of, freshness(no_data|current|stale), last_success_trade_date?, last_success_finished_at?, stale_trading_days?, stale_trading_days_available, last_run_trade_date?, last_run_status?, last_failure?`。
- `RelationChangesMeta`：继承 freshness，并增加 `trade_date, sync_status(success|running|failed|no_run), data_status(changes|no_changes|unknown), last_attempt?, has_successful_scan`。前端 `RelationAttemptInfo` 引用生成契约并包含 `error_code,error_message,finished_at?`。

## 前端

- `src/api/relations.ts`：关系新鲜度/变更的生成契约别名、查询 key、`relationChangesNotice`（区分无变化/运行中/失败/无运行）。
- `src/api/client.ts`：新增 `api.relationSyncStatus(asOf?)` 与 `api.relationChanges(date)`。
- 质量卡片展示“已保存 X / Y 个板块”，说明未完成板块续传及观察时间区间，不把未发布的检查点当成成功成分。
- `src/views/RelationQualityPanel.tsx` + `relations-quality.css`：质量页卡片，展示最后成功截面与观察时间、历史滞后交易日数、freshness 徽章（stale/no_data 显式警示）、当日状态、最近失败原因和最近 5 次运行记录；空变更仅在成功观察后声明“无变化”，失败、运行中或无运行均显式标未知。日历无法确认滞后时显示“未知”而不是具体天数；请求失败时徽章显示“状态不可用”，不展示“从未成功”的确定结论。同日已有成功、最近尝试失败时，明确显示“变更可继续使用，随后一次尝试失败”。已接入 `QualityView.tsx`（`LimitUpArchivePanel` 之后、loading 分支之前，保证始终挂载）。

## 验证

- `go test ./internal/api ./internal/scheduler ./internal/collector` 通过。
- SQLite 关系运行记录与每日预算定向用例通过（`TestRelationSyncRunQueriesReportStatus|TestSumJobAttemptsCoversEveryJobKeyOfADate`）。
- `node --test scripts/relations-quality.test.mjs` 8 项通过；`npx tsc -b` 通过，此前 `npm run build`（`tsc -b && vite build`）也已通过，仅有现有 bundle 大小警告。
- 最终整仓后端 `go test -race -count=1 ./...`、`go vet ./...`，前端生成契约、lint、110 项测试与构建均通过。合成数据页面验收能同时显示 HTTP 429 失败、最后成功日期和历史滞后；详见 [验证记录](validation.md)。

## 迁移边界

- 新增三张临时检查点表，旧失败运行的 stage 已删除，不能凭空恢复旧进度；部署后的新完整板块才开始保存。没有重建全历史成分。
- 既有发布数据不被失败覆盖；旧任务键即使还在队列中也不会出站扫描，由新的一天一个任务键替代。生产未部署，本轮验证使用临时数据库。
- 历史上已用实时成分写入的过去 effective_date 无法用本修复追溯纠正；如需清洗需单独评估，不在本轮范围。
