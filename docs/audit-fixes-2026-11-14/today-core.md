# 今日涨停核心修复：F06 / F07 / F10（低请求 v2 接线）

日期：2026-11-14，上海时区。基线 `fc9dd6c`，本次改动只覆盖今日核心链路；`candidate_history.go`（F04）、relations（F05）、revision（F11）由其他修复负责，本次未触碰。

## 实际改动

### F06 低请求链路真正接线

- 删除了 `api/today_ranking.go` 里“按静态上界分批预取全量候选行情 + 同分钟历史分位 + 暗盘”的两阶段循环。排名只在 `limitup.AnalyzeToday` 内用当日三池 + 本地历史 + 累计标签算一次，算完即定序。
- `attachTodayDisplayQuotes`（api/today_ranking.go）是现在唯一的普通行情上游调用：对最终 Top N 读一次批量快照，只补展示字段（涨跌幅、距涨停、换手、量比、成交额、触板标记）。`limitup.AttachTodayDisplayQuotes`（limitup/today_display.go）保证它不改分数、不改顺序；结果里 `CandidateLimit` 兜底截断，防止把全量候选漏进行情批。
- 行情失败返回 200，`quote_status="failed"`；部分缺行 `partial`；全部成功 `ready`；无候选 `empty`；未配置行情源 `disabled`。整个接口不再因候选行情 503。
- 暗盘资金在排名路径请求数恒为 0（`dark_money_requested_count: 0`，meta `live_dark_money_status: "disabled"`）。用户点候选行的“按需读暗盘”后才发起单股请求，刷新候选和切换快照都不会自动读取全候选。
- 同分钟历史分位（`ReadCandidateHistoryMetrics`）从今日核心路径完全移除，盘中承接子分不再参与总分；该读法的独立能力修复归 F04。

### F07 固定区间主线强度 + 多标签去重

- `ComputeThemeMainline` 改为固定区间 `M = n/(n+3) × max(0,(n−e)/(n+e)) × n/(n+0.5b+d) × 时效`，不再除以本轮最大值；单条弱方向、衰减方向、炸板增多的方向都保持绝对变弱。`e = S×m/U` 的 `S` 是同一 source 全集中“当前封板且至少有一个可识别标签”的股票数，不是主题自身成员数 `n`：THS 按全体封板成员的 THS 标签去重；东财用本地批量关系核实全体封板成员。无全封板资格数时 `concentration_available=false`，不伪造精确值。主线数量上限（原 12 条）取消，展示截断与评分集合解耦。
- 候选分实现设计文档的组合公式：`E = M×(0.60+0.40H)`，`q = 1−(1−E)^(1/n)`，同一只封板成员跨标签只保留最大 q，`Score = 100×(1−Π(1−q))×P_c`（炸板池 `P_c=0.8`）。方向强度不再乘标签出现频次；候选自身历史涨停次数不加分不扣分。
- 每条主线的组内候选克隆对象以 `score = 100×E_direction×(1−broken_discount)` 独立排序；`mainline_fit` 与 `mainline_score` 均为该方向 E，`history_score` 为该方向 H，不沿用跨方向组合结果。统一候选表和原对象仍使用全局组合分。
- `H` 只用每条“候选—封板成员”边 ≥2 个共同日的去重并集 `K/(K+5)`，共同日必须同时满足：双方当日封板、当日分类记录（`ths_theme_tab_stock` 当日 usable 行）里两者都在该题材下。今天的累计标签不回填历史，分类缺失不补零。

### F10 累计标签与覆盖窗口如实表达

- 新增 `ReadAccumulatedThemeProfiles`（repository/sqlite/theme.go）：读到 asOf 为止的全部累计标签，不再被 365 日事件窗口截断；返回 `ThemeCoverage{first_date, as_of, stock_count}`。今日核心改用该读取；原窗口版 `ReadThemeProfiles` 保留给股票研究页。
- 响应新增 `theme_coverage`（data 与 meta 都有），前端今日核心面板显示“累计标签窗口 X ~ Y（N 只股票曾有涨停归因；非全市场成员全集）”。历史曾归因 ≠ 当前有效概念成员，这一限定在界面文案中写明。
- 新增 `ReadThemeDayMembership` 供 H 证据使用（每日期分类成员），与累计标签是两条独立查询。

## 响应字段变化（OpenAPI / schema.d.ts / types 已同步）

`GET /api/v1/limit-up/today-network` 的 `LimitUpTodayNetwork`：

- 新增：`score_version`（"today-core-v2"）、`rank_basis`（"live_events_local_history"）、`quote_status`（empty/disabled/ready/partial/failed）、`quote_fetched_at`（date-time，可空）、`quote_provider`（当前恒空串，占位）、`dark_money_requested_count`（恒 0）、`common_limit_up_days`（事件窗口完整日数）、`theme_coverage`（`{first_date, as_of, stock_count}`，可空）。
- `LimitUpThemeCluster` 新增：`expected_seal_count`（number，可空）、`concentration`（number，可空）、`concentration_available`（boolean）。`weight` 语义变为固定区间强度。
- `LimitUpTodayCandidate` 新增：`theme_evidence[]`（`{code,name,strength,expected_seal_count?,expected_available,common_days,qualified_edges,contribution}`）、`broken_discount`（0 或 0.2）。
- 语义变化（字段仍在但含义降级）：`mainline_score`/`mainline_fit` 现在是最大方向 E；`history_score` 是最大 H；`risk_score/risk_penalty`、`risk_flags` 仅展示，不折分；`live_score` 恒 0；`turnover_percentile`/`main_flow_percentile`/`dark_money_percentile` 及 `*_history_days` 恒空/0（同分钟历史退出该接口）。
- meta 变化：移除 `candidate_static_count`、`candidate_coarse_batches`、`candidate_analyze_calls`、`dark_money_pool_count`、`dark_money_available_count`、`candidate_history_days`；新增 `score_version`、`rank_basis`、`quote_status`、`quote_fetched_at`、`quote_provider`、`theme_as_of`、`theme_coverage`、`common_limit_up_days`；`live_dark_money_status` 恒 "disabled"。
- `frontend/src/api/limitup.ts` 已把 v2 主题证据、覆盖、主线扩展、候选、network 和按需暗盘请求/响应切回 `schema.d.ts` 的 `components` alias；页面不再使用本地重复类型或类型断言。

### 按需暗盘接口与 UI

- handler：`api/today_dark_money.go` 的 `limitUpTodayDarkMoney` 只接受 `trade_date` 和 `at`，每次只向 reader 传一个股票代码。已在现有 `limit-up` 路由组挂到 `GET /api/v1/limit-up/stocks/{code}/dark-money`，沿用该组的鉴权和限流策略；OpenAPI 和生成类型已注册。
- 时间：未传 `at` 且查询今天时，服务端从当前时间向下取最近五分钟交易桶；盘前没有完成桶，返回 200 `status="unavailable"` 且零上游读取。历史 `trade_date` 必须带 `at`；未来日期在调用 reader 前返回 400。
- 数据：成功响应只返回 reader 的原始累计净额 `dark_money`、真实 `snapshot_at` 和 `fetched_at`，不计算暗盘占成交比例，也不读取日终成交额作盘中分母。不可用或失败时省略金额与时间字段，避免把零值伪装成快照。
- meta：`stock_code`、`trade_date`、`at`、`status`、`logical_reads`、`logical_quote_work`、`physical_http_attempts`、`physical_http_attempts_known`。`logical_reads=1` 表示发起一次逻辑读取，不表示缓存未命中；reader 不暴露物理 HTTP 次数，因此物理次数为 `null` 且已知标记为 `false`，失败时另有 `error`。
- UI：按钮根据 `network.snapshot_at` 的上海交易日期和向下对齐的五分钟桶请求；快照变化时清空旧结果、取消在途请求，并用股票代码分别缓存点击结果。盘前尚无完成桶时不发请求，午休对齐 11:30；接口结果不会串到新快照的另一只股票。风险列改名为“风险提示”，未读取的资金或分位不参与检查，提示数值不扣综合分，炸板池 20% 折价单独说明。

### 其他完成与移交事项

1. `quote_provider` 与物理 HTTP 次数统计：`limitup.LiveQuoteReader` 接口目前不暴露供应商与物理发送次数。字段已占位，等行情源暴露统计后回填；当前 meta 里 `quote_provider` 恒空。
2. 三池 30 秒共享缓存与同键并发合并已补：`ths.Client` 以 `trade_date:scope` 缓存完整三池结果，并发 miss 只允许一个调用抓取三池，其余等待同一结果；失败结果不进入缓存。三池查询参数变化仍重算本地，不会各拉一次上游。全量本地结果缓存仍未加。
3. 行情整批读取失败时，接口保留本地排名和 200 响应，并明确回传 `live_unavailable=true` / `quote_status="failed"`；不能再以 `live_candidate=false` 把它误表达成“未请求行情”。

## 测试与验证

分项回归与最终整仓验收均已通过。最终执行了后端全仓 race、vet，前端生成契约、lint、110 项测试与构建，并用合成数据验证点击前暗盘请求为 0、点击一次及刷新后总请求为 1；截图和范围见 [验证记录](validation.md)。没有部署、生产数据库写入或提交。

- 上游预算：`TestTodayDisplayQuoteBudgetCoversOnlyTheFinalTopN`——300 只候选只发 1 次、20 只代码的行情批，暗盘 0 次调用。
- 行情错误降级：`TestTodayDisplayQuoteFailureDegradesWithoutChangingRank`——行情源 EOF 时 200 返回、名次与分数逐行不变、`quote_status=failed`；`TestScoreTodayV2QuotesNeverChangeTheRank` 在公式层锁定不变性。
- 三池并发合并：`TestFetchIntradayTodaySharesConcurrentPoolRefresh`——3 个同时到达的冷缓存请求共享一轮封板两页、炸板、跌停共 4 次分页请求。
- 单弱主题不归一：`TestThemeMainlineKeepsFixedRangeWithoutNormalisation`（唯一主线 Weight=M<1 且与手算公式一致）、`TestThemeMainlineUsesLastResealForFreshness`（时效衰减真实降低绝对强度）。
- `S` 口径反例：`TestThemeConcentrationUsesAllLabeledSealedStocksForS` 锁定 `U=100,m=20,n=2,全体已标注封板S=20` 时 `e=4,C=0`；`TestThemeMainlineWideThemeWithNaturalCoverageHasNoConcentrationBonus` 锁定宽主题自然覆盖不获集中度奖励。缺独立全封板资格数时 `concentration_available=false`。
- 分组独立排序：`TestMainlineCandidateGroupsSortByDirectionSpecificScore` 用全局组合分高、但指定主线 E 低的候选作反例，确认每组成员按自身方向 E 排序，且组内 E/H 字段对应本方向。
- 多标签不重复计分：`TestScoreTodayV2RepeatedLabelsOverSameMembersDoNotStack`（同批成员双标签 = 最强单方向）、`TestScoreTodayV2IndependentMembersAddBoundedEvidence`（独立成员有界递增）、`TestScoreTodayV2SingleDirectionRestoresEAndAppliesBrokenDiscount`（单方向还原 E、炸板 0.8）。
- as_of 覆盖：`TestReadAccumulatedThemeProfilesIgnoresLookbackWindow`（1 月标签在 2 月起窗的窗口读取中消失、累计读取保留并给出 first_date/stock_count）；`TestReadThemeDayMembershipUsesPerDayClassification`（H 证据按当日分类记录、窗口外不计）。
- HTTP 集成：`TestLimitUpTodayNetworkExcludesTodayFromHistory` 更新为 v2 契约（score_version/rank_basis/quote_status/theme_coverage、暗盘 0 次、候选带 theme_evidence）。
- 空库 HTTP：`TestLimitUpTodayNetworkTreatsEmptyArchiveAsAvailableRealtime` 锁定无历史截止日时不查询/不误判累计索引失败，返回 200、`history_available=false`、实时成员和空候选。
- 按需暗盘：`TestTodayDarkMoneyReadsOneClickedStock` 锁定单代码读取、历史 `at`、真实 snapshot 和物理次数未知；`TestTodayDarkMoneyRejectsInvalidBoundariesAndUnavailableRows` 锁定历史缺少 `at`、未来日期和非法时点均零上游，且不可用响应不夹带金额/百分比/成交额；bucket 单测覆盖盘前及午休向下对齐。

- 定向命令：`go test ./internal/limitup -run 'TestAnalyzeTodayV2|TestScoreToday|TestTodayDisplay|TestReadAccumulated|TestThemeMainline|TestTodayThemeCommonDays' -count=1`、`go test ./internal/datasource/ths -run 'TestFetchIntradayToday' -count=1`、`go test ./internal/repository/sqlite -run 'TestReadAccumulatedTheme|TestReadThemeDayMembership|TestAccumulatedThemeCoverage' -count=1`、`go test ./internal/api -run 'TestTodayDarkMoney|TestLatestCompletedDarkMoneyBucket|TestTodayDisplay|TestLimitUpTodayNetwork|TestTodayCore' -count=1` 均通过。
- 前端 `tsc -b`、`eslint src/TodayCorePanel.tsx src/api/limitup.ts src/api/client.ts` 通过；`node --test scripts/metric-hints.test.mjs` 6/6 通过。`git diff --check` 通过。

## 遗留限制

- 按需暗盘 handler、client、UI、路由及 OpenAPI 已完成本地接线与验收，尚未部署到生产。
- `quote_provider`/物理 HTTP 次数统计依赖行情源改造，当前为占位。
- 东财兜底方向的集中度使用板块全集口径（boardDocuments/boardCounts），与 THS 标签全集不是同一覆盖面；各自内部一致，跨源比较强度时应注意。该限制已通过 `concentration_available` 与文案披露，但没有按来源分别标注 U 的数值。
- 全量本地结果缓存与前向检查点快照未实现；刷新仍会完整重算本地关系与候选评分（三池上游读取已共享缓存）。
- 设计文档 `docs/today-core-low-request-2026-11-12/design.md` 描述的公式与本次实现一致；其中“已接入代码”的状态描述在本次之前不成立，现在成立（除上列遗留项）。
