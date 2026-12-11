# ShadowFlow 暗流

面向行业、概念和个股资金趋势研究的单机 Web 系统。Go 服务在交易日 `09:31-11:30`、`13:01-15:00` 每分钟采集完整板块榜，仅供盘中实时展示。每个交易日 `16:30` 从东方财富 `darktrade` 与 `darktradetick` 独立重新抓取行业、概念、个股完整日终榜及 48 个五分钟累计资金点，并在三类资金与日终榜齐全后独立完成当日封存；`16:45` 采集同花顺题材补充，`16:50` 起用登录态采集同花顺涨停受限数据；日常调度已停用逐日 `stock-kline`，改为每周最后一个交易日 `18:00` 执行 `weekly-kline`（`17:55` 代理预热），按周区间一次拉取有成交个股缺失的 48 根未复权五分钟 K 并对变更交易日重新封存修订版本。完整日归档直接按交易日长期累积，每日保存一份主数据，内容变化后追加不可变的封存摘要；日级特征使用交易所日历，`1/3/5/10/20` 日标签当前仅提供未复权价格变化诊断，尚不具备训练资格。各板块类型的盘中工作数据在该板块当日 48 点资金与日终截面完整后由次日 `09:00` 任务独立清理。

东方财富数据源资料见 [项目记忆](项目记忆.md)。`push2/push2his` 的请求参数、Cookie 状态窗口、重试策略和故障判定统一以 [行情接口调用规范](docs/EASTMONEY_PUSH2_API.md) 为准。

## 本地开发

本地开发需要 Go 1.26+、Node.js 22+ 和 npm。生产安全基线以 Dockerfile 的构建工具链和镜像扫描为准，不以本机安装版本判断。

```bash
cd backend
go run ./cmd/server
```

另开终端：

```bash
cd frontend
npm install
npm run dev
```

访问 [http://localhost:5173](http://localhost:5173)。Vite 会把 `/api` 和 `/health` 代理到 `127.0.0.1:8080`。

## 单进程运行

```bash
cd frontend
npm ci
npm run build

cd ../backend
SHADOWFLOW_STATIC_DIR=../frontend/dist go run ./cmd/server
```

访问 [http://127.0.0.1:8080](http://127.0.0.1:8080)。服务默认只绑定本机；未配置 Token 时本地 API 可直接访问。API 规范见 [backend/openapi.yaml](backend/openapi.yaml)，Prometheus 指标位于 `/metrics`。

鉴权由 `SHADOWFLOW_API_TOKEN` 是否为空控制：为空时关闭，有值时开启。开启后，除 `/health/live`、`/health/ready` 和静态页面外，`/api/v1/*` 与 `/metrics` 都需要 Bearer Token。Token 至少 16 个字符。注意：Docker 部署时容器内绑定 `0.0.0.0`，`compose.yaml` 因此只把宿主机端口发布在 `127.0.0.1`；若未配置 Token 就把端口发布到非回环地址，所有数据与 `/metrics` 将无鉴权暴露到网络（Docker 的 iptables 规则还会绕过宿主机防火墙）。带 Token 调用示例：

```bash
curl -H "Authorization: Bearer $SHADOWFLOW_API_TOKEN" \
  'http://127.0.0.1:8080/api/v1/ranks/latest?type=industry'
```

前端会在收到 401 时显示 Token Gate；Token 只保存在当前浏览器标签页的 `sessionStorage`。导出链接会通过带 Token 的前端请求下载，不应把 Token 拼进 URL。

## 数据修补

### 从保留的盘中数据救援

**资源安全约定：不在软路由上运行跨日期汇总、整批 JSON/gzip 组装或主恢复脚本。`recover_intraday.py` 只在本机读取离线副本；不得因读取超时增加并发或重叠重试。**

服务器读取入口为 `scripts/extract_intraday_snapshot.py`，每次只允许一个交易日、一个板块类型、一个五分钟时间点。Linux worker 强制 128 MiB 地址空间、5 秒 CPU、10 秒总运行时间、2 MiB SQLite 页缓存和最多 500 行；未能安装资源限制时拒绝运行。查询只使用精确日期/时间/类型的索引条件，不做跨日扫描、备份或 gzip 压缩。该入口尚未接入自动批量控制器；恢复重启前的故障原因不能确认时，需先取得单次读取授权，保持串行并在首个异常后停止。

worker 在 stderr 输出 `SNAPSHOT_WORKER_LIMITS_INSTALLED` 后才进入数据读取，完成后输出 `SNAPSHOT_READ_DONE`。SSH 登录等待与远端 worker 的运行限制应分别计时；没有收到 worker 启动标记的 SSH 超时不能归类为数据库查询超时，也不得据此自动重试。

`scripts/recover_intraday.py` 仅从本地 SQLite 副本导出独立救援包，不修改生产库、不删除盘中数据、不覆盖已有日终，也不执行原来的 `CompactResearch` 清理路径。

```bash
python3 scripts/recover_intraday.py \
  --database /path/to/database-copy.db \
  --from-date 2026-09-21 --to-date 2026-10-22 \
  --output data/recovery-funds
```

每个缺失的行业/概念分项必须同时具备真实的 `15:00` 代码全集及 `09:35–11:30`、`13:05–15:00` 的 48 个五分钟资金点。逐时点校验代码集合、资金可用标记以及对应成功采集记录的预期/实际数量；缺少 `15:00` 时不使用 `14:55` 代替，缺点不插值。已有日终分项一律保留，即使原分项不完整也不会自动替换。

可恢复资金单独写入 `recovered_board_close.csv`、`recovered_board_money_5m.csv`。清单记录来源、原始完整性状态、失败原因、代码集合摘要及文件 SHA-256。资金只代表盘中实际观察值，不包含盘后修订；成交额等缺失行情字段不会用估算值填充。缺失个股五分钟 K 线不能从板块资金重建，救援包不自动封存为完整研究归档。

可以附加历史日 K 补全，先限制到少数板块验证：

```bash
python3 scripts/recover_intraday.py \
  --database /path/to/database-copy.db \
  --from-date 2026-09-21 --to-date 2026-10-22 \
  --output data/recovery-with-ohlc \
  --ohlc --codes BK0448 BK1650
```

日 K 使用 `klt=101,fqt=0`，每板块一次拉取目标多日范围，校验代码、市场、日期、重复行、OHLC 关系、量额及前收/涨跌幅一致性。前收由上游收盘减涨跌额计算；保留原始 JSON 和摘要。合并结果单独写入 `recovered_board_close_with_ohlc.csv`，盘中涨跌幅另存为 `intraday_change_pct`，资金来源不改变。请求间隔默认 3 秒，连续两次失败停止，不无限重试，失败不影响资金包导出。间隔是工程退避措施，不代表东方财富公开限流规则。

离线验证可以使用 `--raw-directory /path/to/raw`，文件名为 `90.BK0448.json` 等；调用者需确认原始请求使用了未复权日 K。输出目录必须不存在。导出先用 SQLite online backup 固定数据库版本，需要容纳一份未压缩副本的额外磁盘空间；最终以目录重命名发布，失败不会留下半成品目标目录。脚本不接入生产 API/动态筛选，是否将救援数据用于筛选和分析需另行明确口径。

- **整日资金重采**：`./collect -task end-of-day -date YYYY-MM-DD`（生产同路径，含限速/熔断/质量核算；上游仅保留约 5 个交易日）。三类资金与日终榜齐全后会独立封存资金版本；若该日个股五分钟 K 线因重采失效或缺失，还需运行 `./collect -task stock-kline -date YYYY-MM-DD` 或区间补采 `./collect -task stock-kline-range -from YYYY-MM-DD -to YYYY-MM-DD` 补齐五分钟 K 并重新封存。
- **个别盘中分钟缺失**：`backend/cmd/backfill_minutes`（`--trade-date`/`--clocks` 参数化；collect → insert → verify 三步，payload 有错误时 insert 会拒绝执行）。
- 历史上的 `backfill_stock` / `backfill_concept` 已删除，资金修补统一走 `collect -task end-of-day`，个股五分钟 K 补采及重封存统一走 `collect -task stock-kline-range`（或单日 `collect -task stock-kline`）。

分批资金采集先写隔离暂存表，只有候选代码全集均具备 48 点时，才在单个事务内替换对应主归档并更新质量清单。中途失败或发布事务失败不会覆盖旧归档；完成/失败运行的暂存数据会清理，过期运行由维护任务回收。成功替换个股资金后，旧 K 线会失效并等待上述行情任务补齐。

日终数据接口：

```bash
curl 'http://localhost:8080/api/v1/ranks/daily-close?type=industry&trade_date=2026-08-13'
curl 'http://localhost:8080/api/v1/ranks/daily-close?type=concept&trade_date=2026-08-13'
curl 'http://localhost:8080/api/v1/ranks/daily-close?type=stock&trade_date=2026-08-13'
curl -o daily-close.csv 'http://localhost:8080/api/v1/research/daily-close/export?trade_date=2026-08-13'
curl 'http://localhost:8080/api/v1/stocks/300308/boards?as_of=2026-08-13'
curl 'http://localhost:8080/api/v1/stocks/300308/research-5m?trade_date=2026-08-13'
curl 'http://localhost:8080/api/v1/boards/concept/BK1128/stocks?as_of=2026-08-13'
curl 'http://localhost:8080/api/v1/relations/changes?trade_date=2026-08-13'
```

## 今日监控：控盘度与排名变化

“今日监控”的行业/概念表显示 **控盘度排名**，主数字为当前名次，旁边的小标为相对上一交易日收盘的名次变化。

- “暗盘排名”是上游暗盘榜原始排名；“控盘度排名”按控盘度降序计算。
- 估算成交额 = `abs(dark_money) / dark_activity`；活跃度使用接口原始小数。
- 今日监控板块控盘度 = `main_money_inflow / 估算成交额 × 100`（要求 `money_available`、`dark_money != 0` 且 `dark_activity > 0`），保留两位小数，不带 `%`。主力净流入已经含暗盘，不再叠加一次暗盘资金。
- 今日最新完整截面与前一个交易日的完整收盘截面，分别按控盘度降序排名。行业、概念分开计算，两日均采用上述估算口径；动态筛选和收盘个股使用归档的日终成交额。
- 排名变化 = `昨日控盘排名 - 今日控盘排名`。上升小标显示红色 `↑3`，下降显示绿色 `↓2`，持平显示 `—`；缺少昨日数据时小标显示 `--`，当前名次仍然保留。仅当昨日全榜可用且没有此代码时，显示“新入榜”。悬停可查看比较日期及两日名次。
- 排名使用未四舍五入的控盘度；完全相同值并列（如 `1、1、3`）。搜索、分页及其他列的排序不改变控盘排名，表头按当前控盘度名次排序。
- `GET /api/v1/ranks/latest` 的 `meta.previous_trade_date` 使用现有交易日历，根据实际展示的快照日确定；不以自然日减一，也不跳过缺档日。周末、节假日或快照滞后时，页面明示比较日期。
- 前端按代码顺序读取 `daily-close` 的全部分页，校验日期、类型、总数、页长度及重复代码。任意页缺失或失败时不使用部分榜单计算排名。基线缺失时随自动刷新重试，也可点击“立即刷新”重试。

最新榜单元数据提供前一交易日，排名计算在前端完成。旧后端未返回比较日期时，当前排名仍可展示，变化小标为 `--`。

今日监控榜单和收盘个股榜的字段按钮支持勾选显示列，默认全部展示，至少保留一列，可恢复默认。两个表格分别保存到浏览器 `localStorage` 的 `shadowflow.monitor.columns.v1` 和 `shadowflow.stocks.columns.v1`，移动端也遵循勾选结果。收盘个股的“控盘度”使用 `main_money_inflow / turnover × 100`，要求 `money_available` 且 `turnover > 0`，保留两位小数、不带 `%`；资金不可用或 `turnover <= 0` 时显示 `--`。

今日监控的级联成分股表同时展示近 365 个自然日的收盘涨停、触板、炸板、封板率和跌停天数，默认按收盘涨停次数降序排列。统计读取本地涨停、炸板、跌停三池归档，并按板块截面日截止；未采集日不补零。接口返回实际归档首末日期和完整样本日数，归档不可用时股性列显示 `--`，不会把缺失误写成 0 次。封板率 = 收盘涨停天数 / 触板天数，跌停独立统计，不进入上涨侧分母。

## 股票联动与股性

“股票联动”页面以同花顺涨停聚焦的完整涨停池、炸板池、跌停池为独立事件数据源，不依赖日 K、五分钟行情或成份归档。直接查看股票支持代码、中文名称、拼音首字母/全拼；按 30/90/180/365 自然日回看，先按同花顺涨停简图（`tab_list/all_tab_data`）的历史累计分类标签做股票多标签聚类，再保留全市场同日涨停/触板/跌停共振口径；展示同题材联动、条件共现率、Jaccard、提升倍数与共同日期，以及封板/炸板/回封、开板次数、首次触板时段、跌停频率和触涨停后跌停记录。未分类/其他/原因不明的分类不参与聚类，东财行业/概念不作为题材主线来源。缺失日期不补零、未知开板次数不当成零，小样本明确提示。

日常事件采集由独立 `end-of-day-events` 盘后子任务执行，在交易日 `16:30`、`16:35`、`16:40` 发出邀请；单次预算 10 分钟，最多 3 次尝试。同花顺题材补充由独立的 `ths-focus` 子任务在 `16:45` 触发，受限的同花顺账号数据由独立 `ths-account-data` 子任务在 `16:50`、`17:10`、`17:50` 采集（要求先有当日涨停事件归档）；每周最后一个交易日 `18:00` 的 `weekly-kline` 排在上述同花顺任务之后运行。服务启动时在非盘中窗口恢复最近交易日，交易日 `09:30–16:00` 不恢复。开关 `SHADOWFLOW_LIMIT_UP_ARCHIVE_ENABLED` 在 `compose.yaml` 中默认 `true`，直接运行 Go 程序时默认 `false`，既有实时、盘后行情及成份开关保持原状。

今日监控的板块成分股、动态筛选的个股结果和收盘个股均提供“联动/股性”快查。快查默认回看 365 自然日、最少共同 1 次，并可调整回看周期、市场范围、共现事件、最少共同次数和 Top 5/Top 10；联动结果按共同次数降序展示，便于识别与当前股票最常同步异动的对象。快查与完整页显示实际事件样本截止日；完整页 URL 保存研究上下文和返回来源（`monitor`、`focus` 或 `stocks`），支持候选股票搜索和六位代码手输。事件明细与共同日期可查看；点击事件日期跳回收盘个股尚未实现。

完整研究页提供“今日涨停核心”：当日涨停、炸板、跌停三池决定当前方向，本地事件和分类证据决定候选排名。标签读取截至历史截止日的全部已存同花顺涨停简图分类，并展示最早日期和覆盖股票数；这表示曾有涨停归因，不是当前有效概念成分全集。个股没有有效标签时才使用本地东财关系兜底，无法核实的分类不强行合并。

主线强度使用固定区间的封板数量、集中度、封板质量和时效，不按本次最大值归一化，因此弱题材和过时题材仍会变弱。候选历史增强只使用双方在历史同日、同题材封板的合格关系，日期取去重并集；同一封板成员跨多个标签只贡献一份最强证据。标签出现频次、个股自身涨停次数和普通实时行情不参与候选总分，当前炸板候选折价20%。公式是待验证的规则，未宣称收益回测有效；详细契约见 [低请求设计](docs/today-core-low-request-2026-11-12/design.md) 与 [修复记录](docs/audit-fixes-2026-11-14/today-core.md)。

排名完成后只对最终 Top N 读取一批普通行情作展示，行情失败时仍返回原有分数和顺序，并标记 `quote_status=failed/partial`。排名刷新不读取暗盘，也不读取候选自身同分钟历史分位。三池以日期和 scope 共享30秒缓存，并合并并发读取；改变本地参数不会各拉一轮三池。`candidate_quote_read_count` 表示交给行情读取器的股票代码数，不是物理 HTTP 次数；供应商实际发送数尚未暴露时不推断。页面保留手动刷新，显示事件与行情的实际时点。

采集质量页已接通只读事件分项 quality API，区分 `disabled`、`not_collected`、`running`、`failed`、`complete`，并显示涨停、炸板、跌停三池数量、完整零事件日、最近采集时间和失败原因。首次历史回补仍由用户手动执行，不自动采全年，也不伪造行情。

手工回补/修复入口为在 `backend` 中运行 `go run ./cmd/collect -task limit-up -date YYYY-MM-DD`。命令先向 `SHADOWFLOW_DATABASE_PATH` 指定的数据库写入运行记录，再低频串行抓取并验证三池，全部通过后原子发布；失败保留旧完整版本与失败运行记录。研究页面和 quality 接口只读本地数据，不触发采集。模块职责、跨页协作、指标口径与 URL 参数见 [股票联动与股性](docs/STOCK_LINKAGE_AND_BEHAVIOR.md)。

股票联动页的“题材与连板补充”读取独立盘后归档，展示同花顺涨停简图分类（`tab_list/all_tab_data`）、分类成员、源涨停原因、连板梯队、市场摘要和两日晋级对照；部分源接口没有日期回显，页面明确标注覆盖限制。已归档的分类会同步生成 `ths_theme_tab_day/ths_theme_tab_stock` 分类-股票-日期索引，用于历史累积画像；首次启动自动回填已有 payload，之后随 `ths-focus` 原子更新。手工入口为 `go run ./cmd/collect -task ths-focus -date YYYY-MM-DD`，一年回补为 `go run ./cmd/collect -task ths-focus-range -from YYYY-MM-DD -to YYYY-MM-DD`。三池计数异常只在完整分页与炸板/跌停交集证据吻合时校正，同时保留源计数和证据代码。

公开复盘接口继续匿名访问。受限的同花顺指标查询使用独立会话管理器，配置凭据后支持过期自动登录、并发合并刷新和原请求单次重放；错误密码、验证码和设备确认停止自动密码重试。独立 `ths-login` 写入的新会话会被常驻服务在后续请求时重新加载；会话文件配置在CLI和服务中均生效。账号归档拒绝显式未授权指标，保留指标映射，并按股票身份补采缺项。凭据录入、会话保存与 `ths-login`、`ths-auth-status`、`ths-account-data` 命令见 [同花顺接口与登录](docs/THS_FOCUS_API.md)。

## 动态连续筛选

前端“动态筛选”页允许分别为概念和个股添加或删除任意条件，选择“全部满足”或“任一满足”，并配置连续交易日数、是否仅主板、是否排除 ST、个股是否必须属于命中概念。内置初始模板就是原始策略：连续 3 日，概念成交额大于 500 亿元、个股成交额大于 2 亿元，换手率大于 3%，涨幅 1%–6%，控盘度 1.5–6。动态筛选控盘度按 `(regular_money + dark_money) / turnover × 100` 即时计算（必须满足 `money_available` 且 `turnover > 0`，`turnover <= 0` 时标记该指标不可用；API 字段名沿用 `control_coefficient`，区别于研究特征表 `daily_feature.control_coefficient = signed_dark_activity / turnover_rate` 的换手率口径），前端统一显示为两位小数、不带 `%`。

筛选读取本系统已经原子归档的完整 `daily_close`，不请求东方财富概念历史 K 线。只有累积日期达到所选连续日数才会计算结果；不足时接口明确返回 `ready=false`，不会补值或推测。停牌个股不会使整日失效，但它本身因缺少可用行情而不会入选。

通用接口为 `POST /api/v1/focus/scan`。API 使用原始单位：资金/成交额为元，百分比型行情字段为小数，控盘度为已乘 100 的数值；前端会自动换算资金与行情字段的展示单位。

筛选先对全量候选执行轻量资格判断和排序，再为最多 500 条概念及 500 条个股生成逐日解释。截断不改变合格概念的成分股范围，响应仍提供完整合格数量和截断标志。两种筛选接口共用一个并发槽，忙时返回 `503 scan_busy` 与 `Retry-After`；ST 状态及股票名称以所选日的日终记录为准，不使用旧成员关系中的名称。

请求示例：

```bash
curl -X POST 'http://localhost:8080/api/v1/focus/scan' \
  -H 'Content-Type: application/json' \
  -d '{
    "as_of":"2026-08-14",
    "consecutive_days":3,
    "concept_match":"all",
    "concept_conditions":[{"field":"turnover","operator":"gt","value":50000000000}],
    "stock_match":"all",
    "stock_conditions":[{"field":"turnover","operator":"gt","value":200000000}],
    "stock_scope":{"main_board_only":true,"exclude_st":true,"require_qualified_concepts":true}
  }'
```

可用操作符为 `gt`、`gte`、`lt`、`lte`、`eq`、`between`；可用字段见 `backend/openapi.yaml`。兼容接口 `GET /api/v1/focus/three-day?as_of=YYYY-MM-DD` 执行上述完整初始模板。

前端长列表采用固定分页：首页行业/概念榜和板块成分股每页 25 条，采集运行记录每页 20 条，收盘个股榜由后端分页且每页 100 条。单日日期仍使用日期控件；当天非交易日时默认回退到上一个交易日。

## 斐讯 N1 部署

建议系统为 64 位 Armbian，SQLite 数据目录必须放在 USB 外接 SSD。不要将高频数据库写入长期放在 N1 内置 eMMC。

上线先比较**当前线上版本到目标版本**的完整变更：未涉及数据库结构、迁移、存储格式或数据改写时，**不执行上线前数据库备份**，只保留原 Compose/镜像并做健康与功能验证；涉及数据库变更时才做前置备份，启用冷库时必须成对备份。常规定时备份保持不变，不能把它与每次上线绑定。具体判定、操作和回滚见 [N1 上线流程](docs/N1_RELEASE.md)。

服务器 `/mnt/data/docker-compose.yml` 中先将 `shadowflow.image` 设为已经通过 CI 的固定镜像摘要，再只更新该服务：

```bash
echo "$GHCR_READ_TOKEN" | docker login ghcr.io -u "$GHCR_USER" --password-stdin
docker compose -f /mnt/data/docker-compose.yml pull shadowflow
docker compose -f /mnt/data/docker-compose.yml up -d --no-deps --pull never shadowflow
```

仓库地址为 `github.com/roiding/shadowflow`。GHCR 私有包需要具有读取权限的 Personal Access Token；公开包可以省略登录。`compose.yaml` 使用发布镜像，没有 `build` 配置；日常部署应使用 Actions 产出的固定镜像标签或摘要。

GitHub Actions 位于 `.github/workflows/arm64-image.yaml`。它先在 `verify` 任务中运行 Go race 测试/`go vet`、脚本回归和 React lint/test/build，再传入 `SKIP_BUILD_TESTS=true` 构建 `linux/arm64` 镜像（独立执行 `docker build` 时 `ARG SKIP_BUILD_TESTS=false` 默认仍会在镜像构建阶段运行后端测试/vet 与前端 lint/test/build）；只有 npm 漏洞检查及 `govulncheck` 对实际目标架构的 `shadowflow`、`collect` 两个二进制扫描都成功，才可生成最终镜像。发布前另以 Trivy 检查最终镜像的操作系统和库，HIGH/CRITICAL 告警（包括尚无补丁的告警）会阻止发布；再经 QEMU 只读挂载 `scripts/tests/alpine-smoke.sh` 验证就绪、鉴权、静态页面和 Alpine 备份/日历脚本。所有门槛通过后，`main` 分支推送、`v*` 标签或手工触发才发布 GHCR，Pull Request 不发布。

容器基线固定为 `golang:1.27.5-alpine3.24`、`node:22.23.2-alpine3.24` 和 `alpine:3.24.1`；`golang.org/x/text` 使用 v0.43.0。Go 构建设置 `GOTOOLCHAIN=local`，避免自动改用未核验版本；`go.mod` 的 1.26.0 仅是语言最低要求，不是生产安全补丁要求。本机 Go/Node 无需为部署改装。运行时不包含 Go/Node 工具链，包含服务、采集器、静态前端、SQLite 和用于同花顺登录握手的 Chromium（基础 APK 层缓存于 `VULN_DB_REFRESH` 增量 `apk upgrade` 之前）；Compose 内存限制为 1536 MiB。前端为 TypeScript ESLint 的间接依赖固定 `minimatch` 11.0.10，并通过锁文件使用 `cross-spawn` 7.1.2。

CI 每轮设置不同的 `VULN_DB_REFRESH`，重新更新运行时 Alpine 包并执行漏洞扫描，不复用旧安全结果。手动源码构建也应刷新该参数：

```bash
docker buildx build --platform linux/arm64 --load \
  --build-arg VULN_DB_REFRESH="$(date -u +%Y%m%dT%H%M%SZ)" \
  -t shadowflow:local .
```

构建和扫描需要外网访问官方依赖及漏洞库；失败不会降级为放行。手动构建仍需执行最终镜像扫描和容器烟雾检查，不能以本地源码扫描代替。工具链标签需随安全更新维护，并通过相同门槛后再部署。

关键环境变量：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `SHADOWFLOW_DATABASE_PATH` | `/data/shadowflow.db` | SQLite 文件路径，固定配置 |
| `SHADOWFLOW_CALENDAR_PATH` | `/app/config/trading_calendar.json` | 本地交易日历 |
| `SHADOWFLOW_CALENDAR_AUTO_UPDATE` | `true` | 覆盖期不足时是否从交易所年度休市安排自动刷新 |
| `SHADOWFLOW_CALENDAR_SOURCE_URL` | 上交所年度休市安排页 | 自动更新来源 |
| `SHADOWFLOW_CALENDAR_REFRESH_LEAD_DAYS` | `45` | 距离显式日历到期多少天时开始刷新 |
| `SHADOWFLOW_STATIC_DIR` | `/app/web` | React 构建产物 |
| `SHADOWFLOW_PAGE_SIZE` | `100` | 上游分页大小 |
| `SHADOWFLOW_REQUEST_TIMEOUT_SECONDS` | `12` | 单次上游请求超时秒数（Go 二进制与 `compose.yaml` 默认均为 `12`，范围 `1..300`） |
| `SHADOWFLOW_SQLITE_READ_CONNS` | `4` | SQLite 并发只读连接池上限（范围 `1..32`） |
| `SHADOWFLOW_QUOTE_BASE_URLS` | `https://push2.eastmoney.com,https://push2delay.eastmoney.com` | 行情接口候选域名；主域空响应、网络错误或临时服务错误时切换 delay 域 |
| `SHADOWFLOW_MARKET_PROVIDER_COOLDOWN_SECONDS` | `300` | 行情供应商失败后的冷却秒数（10..3600）；冷却期内后续请求直接使用同花顺备源，不重复撞故障源 |
| `SHADOWFLOW_PROXY_POOL_URL` | 空 | 新版代理池服务根地址或 `/api/v1`；为空时上游直连，配置后严格走代理 |
| `SHADOWFLOW_PROXY_POOL_TOKEN` | 空 | 本项目的项目 API Key，不使用管理 Token |
| `SHADOWFLOW_PROXY_POOL_SOURCE_IDS` | 空 | 允许的来源 ID，逗号分隔；空值继承项目授权范围 |
| `SHADOWFLOW_PROXY_POOL_PREWARM_COUNT` | `8` | 每轮预热目标上限，范围 1..100（默认 8）；根据请求数与并发动态小批预热，不再固定预热 100 |
| `SHADOWFLOW_PROXY_POOL_PREWARM_TIMEOUT_SECONDS` | `120` | 单目标预热预算，最多 600 秒 |
| `SHADOWFLOW_PROXY_POOL_POLL_SECONDS` | `2` | 预热任务状态轮询间隔 |
| `SHADOWFLOW_PROXY_POOL_ACQUIRE_TIMEOUT_SECONDS` | `30` | 单次领取/续租的服务端预算，不挤占业务 HTTP 的单次超时 |
| `SHADOWFLOW_PROXY_POOL_REQUEST_TIMEOUT_SECONDS` | `5` | 预热创建、查询、反馈及释放的控制请求超时 |
| `SHADOWFLOW_PROXY_POOL_COOLDOWN_SECONDS` | `300` | 新分配的项目 CD，健康 sticky 续租不清空或绕过 CD |
| `SHADOWFLOW_PROXY_POOL_MAX_ATTEMPTS` | `3` | 单个上游请求最多尝试的代理数 |
| `SHADOWFLOW_PROXY_POOL_PROTOCOLS` | `http,socks5` | 允许使用的代理协议 |
| `SHADOWFLOW_PROXY_POOL_DIRECT_FALLBACK` | `false` | 新版接入必须保持 false，不允许绕过预热或代理供应不足 |
| `SHADOWFLOW_SCHEDULER_ENABLED` | `true` | 是否运行盘中和盘后采集调度；健康检查或只读 API 模式可设为 `false` |
| `SHADOWFLOW_LIMIT_UP_ARCHIVE_ENABLED` | Go `false` / Compose `true` | 是否启用独立 `end-of-day-events` 涨跌停事件、`ths-focus` 题材补充与同花顺账号数据盘后归档；直接运行 Go 程序默认 `false`，`compose.yaml` 默认 `true` |
| `SHADOWFLOW_LIMIT_UP_SCOPE` | `HS,GEM2STAR` | 事件归档范围，可选 `HS,GEM2STAR` 或 `HS,GEM2STAR,ST,NEW` |
| `SHADOWFLOW_THS_AUTO_LOGIN` | Go `false` / Compose `true` | 同花顺账号自动登录；直接运行 Go 程序默认 `false`，`compose.yaml` 默认 `true`，要求凭据与 `SHADOWFLOW_THS_HEADLESS_BROWSER` |
| `SHADOWFLOW_THS_USERNAME` / `SHADOWFLOW_THS_PASSWORD` | 空 | 同花顺账号凭据（compose 环境变量，`docker inspect` 可见）；与凭据文件二选一 |
| `SHADOWFLOW_THS_HEADLESS_BROWSER` | `/usr/bin/chromium-browser` | 无头浏览器路径，登录态写入数据库 `ths_session` 表 |
| `SHADOWFLOW_THS_CHROME_ARGS` | 容器内 `--no-sandbox --disable-dev-shm-usage` | 无头浏览器附加启动参数（空白分隔） |
| `SHADOWFLOW_SUCCESS_RUN_RETENTION_DAYS` | `30` | 成功/跳过的采集运行记录保留天数 |
| `SHADOWFLOW_FAILURE_RUN_RETENTION_DAYS` | `180` | 失败/部分成功的采集运行记录保留天数，必须不少于成功记录保留天数 |
| `SHADOWFLOW_BACKUP_RETENTION_DAYS` | `3` | 有效压缩备份保留数量，必须为正整数，不是自然日；只清理自动命名且校验通过的备份及其 sidecar |
| `SHADOWFLOW_API_TOKEN` | 空 | 非空时开启 `/api/v1/*` 和 `/metrics` 的 Bearer Token 鉴权，至少 16 个字符；为空时关闭 |

其余运行参数已固定在 `compose.yaml` 中，通常不需要额外配置。

代理池接口格式和运行策略见 [docs/PROXY_POOL_API.md](docs/PROXY_POOL_API.md)。代理池只作用于东方财富上游请求，代理控制 API 和交易日历请求保持独立。服务启动不访问代理池，启用调度后在采集前发起异步预热并等待真实完成；供应不足不阻止只读 Web 服务启动。

成分同步每天 `07:00` 启动一个持续任务，`06:55` 提前预热；失败后间隔30分钟，在当天盘前、午休及收盘后的窗口继续，非交易日全天视为休盘。盘后资金归档在交易日 `16:25` 预热，周度五分钟 K（`weekly-kline`）在每周最后一个交易日 `17:55` 预热。提前预热不是预约存活代理，业务启动时过旧的完成结果会重新检查/预热，领取时仍由代理池验证当前资格。所有 Go 上游采集共用最多四个代理 worker，健康会话续租、失败反馈并释放后换代理，五分钟正式主路径直接请求 `klt=5,fqt=0`，不再合成一分钟数据。Go 二进制与 Compose 对上游业务请求默认均采用 12 秒超时，可通过环境变量调整。

`backend/config/trading_calendar.json` 已内置 2026 年 A 股休市日期、`covered_years` 和 `valid_through`。服务每天检查覆盖期，距离到期不足阈值时读取交易所年度休市安排；只有年度标题、日期范围和最少假日数全部校验通过才原子替换，失败时保留旧文件。刷新保留已有年度，缺失的中间年份不按工作日推断；当前年度缺失时优先补该年度。覆盖状态同时出现在 `/api/v1/system/status` 和 Prometheus 指标中。

## 备份和恢复

`backup.sh` 是手动备份脚本，使用 SQLite `.backup`，不会直接复制 WAL 模式下可能不完整的主文件：

```bash
docker exec shadowflow /app/scripts/backup.sh
```

备份先在备份目录的独立暂存目录中执行 SQLite `integrity_check` 和 gzip 校验，再通过同文件系统的硬链接占用最终名称，不覆盖并发备份；同秒重名会等待下一秒重试。最后发布 `.db.gz.sha256`，作为完成标记，配套 `.meta` 保存关键表计数。该目录所在文件系统需支持硬链接。

`SHADOWFLOW_BACKUP_RETENTION_DAYS` 默认保留最近 3 个有效备份：只有自动命名、同时具备 `.meta` 和 `.sha256`、摘要及 gzip 校验通过的归档才计数、参与清理。半成品、损坏文件和手工命名文件不挤占名额，也不自动删除；异常退出遗留的隐藏暂存目录需在确认无备份进程后人工清理。备份目录需容纳未压缩快照、压缩暂存文件及保留副本。`backup.sh` 仍可在任何时间手动执行。

线上自动任务应调用先判断交易日的包装脚本：

```bash
docker exec shadowflow /app/scripts/auto-backup.sh
```

它通过 `/app/collect -task is-trading-day -date YYYY-MM-DD` 读取 `SHADOWFLOW_CALENDAR_PATH`，复用服务的 JSON 日历解析与日期校验，不打开数据库、不读取上游。周末或休市日跳过，显式 `workdays` 覆盖周末；文件缺失、JSON/日期非法或节假日与工作日冲突时失败，不调用备份。主机 cron 仍可每天触发入口。非容器环境可设置 `SHADOWFLOW_COLLECT_BIN` 和 `SHADOWFLOW_BACKUP_SCRIPT` 指向本机程序。

恢复会对传入归档的私有副本计算 SHA-256，再解压同一副本；不使用 sidecar 中的文件路径寻找被校验文件。新 sidecar 只记录文件名，旧版绝对路径 sidecar 和迁移后的归档也兼容。恢复验证需要数据库目录中的临时空间，可先做不落库验证：

```bash
docker compose run --rm --entrypoint /app/scripts/restore.sh shadowflow \
  /backups/shadowflow-YYYYMMDD-HHMMSS.db.gz --dry-run
```

恢复时先停止服务，再运行：

```bash
docker compose stop shadowflow
docker compose run --rm --entrypoint /app/scripts/restore.sh shadowflow /backups/shadowflow-YYYYMMDD-HHMMSS.db.gz
docker compose start shadowflow
```

## 热冷分钟存储

完整实施与验收见 [热冷存储运行手册](docs/database-hot-cold-implementation.md)。启用
`SHADOWFLOW_COLD_DATABASE_PATH=/data/shadowflow-cold.db` 前，先升级并验证旧冷库表结构。
后端以只读连接合并历史分钟数据，热库修正优先；冷库异常不再表现为空结果。

启用后，`backup.sh` 改为生成带两库清单与摘要的 `.bundle.tar`；`restore.sh` 对两库一起
验证/恢复，并在中断时阻止服务打开半恢复状态。旧单库备份不能在冷库模式下单独恢复。
默认保留十个已完成交易日加当日工作数据；盘后 `auto-archive.sh` 逐日复制、全字段校验并
持久提交冷副本后才删除热副本。部署验证通过后再安装归档任务，不在盘中做搬迁或 VACUUM。

恢复工具可通过 `--cold-database` 纳入旧分钟和尚存的采集运行凭据；缺少凭据仍不宣称完整。

## 手工补采

服务停机或错过盘后任务后，可以使用管理命令补采。补采板块时必须提供真实采样时间，不应把历史收盘数据伪装成盘中分钟序列：

```bash
cd backend
go run ./cmd/collect -task boards -date 2026-08-13 -at 14:30
go run ./cmd/collect -task end-of-day -date 2026-08-13
go run ./cmd/collect -task stock-kline-range -from 2026-08-10 -to 2026-08-14
go run ./cmd/collect -task stock-kline -date 2026-08-13
go run ./cmd/collect -task cleanup -date 2026-08-14
go run ./cmd/collect -task maintenance -date 2026-08-14
go run ./cmd/collect -task analytics -date 2026-08-14
go run ./cmd/collect -task relations -date "$(TZ=Asia/Shanghai date +%F)"
```

镜像部署可直接使用内置的 `/app/collect`，它会沿用 Compose 中的数据库挂载和环境变量：

```bash
docker compose run --rm --entrypoint /app/collect shadowflow -task relations -date "$(TZ=Asia/Shanghai date +%F)"
```

`end-of-day` 在 `16:30` 执行，失败时于 `16:35`、`16:40` 补试，原子写入行业、概念、个股各自的完整日终榜和 48 个盘后修订资金点，并在三类资金与日终榜均完整时立即独立封存当日资金归档（`SealEndOfDayFunding`）。`ths-focus` 在 `16:45`、`ths-account-data` 在 `16:50/17:10/17:50` 执行。日常调度不再运行逐日 `stock-kline`，改为在每周最后一个交易日 `18:00` 运行 `weekly-kline`（`17:55` 预热），对本周已归档日终个股截面中缺失五分钟 K 的股票每只发起一次区间请求（等同 CLI `-task stock-kline-range`），校验每日完整 48 桶后落库，并对写入更新的交易日重新封存修订版本与重算特征。单日手工修复仍可使用 `-task stock-kline -date YYYY-MM-DD`，主源为东财直接五分钟，失败后切换到同花顺 `single_kline` 的 `adjust_type=actual`（不复权，来源记为 `ths_kline_5m_actual`）；不再把 241 根一分钟 `trends2` 报价聚合为五分钟 K（一分钟数据仅在单日路径首根开盘价与日 K 不一致时用于修正首根），历史归档里已有的 `stock_trends_1m_241` 来源仅作识别，不再新增。K 线任务均以对应日已归档日终个股截面为候选源，每只股票某日只有完整 48 根才落库。`cleanup` 每天 `09:00` 按板块类型独立检查：某板块类型当日 48 点资金与日终截面完整即可清理该类型的盘中分钟工作数据，不再被个股五分钟 K 周度延迟或另一板块类型阻塞；`20:30` 的 `storage-archive` 负责将超过热保留窗口的盘中分钟归档至冷库。

调度实例持久化在 SQLite `scheduled_job` 表中，使用原子 claim 和 lease 防止进程重启后重复执行；失败任务按类型保留重试预算，过期 lease 会自动回到队列。启动时会回补当日已错过且可安全重放的非分钟级任务。盘中采集、关系同步和盘后归档使用独立调度通道，关系扫描变慢不会阻塞分钟采集。每天 `09:05` 维护任务会按保留策略清理运行日志、调度任务、回收旧的临时原始响应、执行被动 WAL checkpoint，并按约 30 天周期运行 `PRAGMA optimize`。`/api/v1/research/quality` 的 `meta.archive_manifest` 提供统一的每日归档清单、代码集合摘要、来源契约和校验错误。

## 归档完整性和分析数据

每个交易日只保留一份日终三榜、板块 48 点、个股资金/K 线、K 线来源和日终原始响应。`revision_id` 绑定封存内容摘要；同日重采后的内容发生变化时追加版本，原摘要保持不变。原始行情只物化当前一份，因此过期版本或尚未重新封存的数据不能借当前行冒充旧版本；历史版本元数据仍可查。常用接口：

```bash
curl 'http://localhost:8080/api/v1/research/revisions?trade_date=2026-08-14'
curl 'http://localhost:8080/api/v1/ranks/daily-close?type=stock&trade_date=2026-08-14&revision_id=<revision_id>'
curl 'http://localhost:8080/api/v1/research/features?trade_date=2026-08-14&type=stock'
curl 'http://localhost:8080/api/v1/research/labels?trade_date=2026-08-14&type=stock&horizon=5'
```

日级特征包括有符号暗盘活跃度、资金强度、控盘系数、横截面百分位、`5/10/20/60` 日自身百分位、排名变化、连续流入、资金加速度，以及 48 点曲线的早/午/尾盘占比、最大流入流出时段、尾盘加速度、回撤、反转和价资背离。滚动窗口按交易所日历判断连续性；缺少中间交易日会打断窗口，对应字段保持空值，不靠更早归档补满样本数。未覆盖日期不回退为普通工作日。

标签的目标日严格按交易所日历偏移，不因五分钟归档缺失而跳到更晚日期。已有目标日收盘但尚未封存时可生成明确标为未封存的诊断行。当前没有公司行动数据，未复权价格比不能当作持有收益：HTTP 与导出默认排除未通过资格校验的标签；仅显式 `include_unqualified=true` 或导出 `--include-unqualified-labels` 时可读取诊断值。旧标签标为 `legacy_unqualified` 保留；极值只采样未来每日收盘，`path_close_days` 报告实际路径天数，不冒充日内最大收益/回撤。

K 线已经落库但封存失败时，常规重试和启动恢复仍会执行封存；内容摘要未变化且特征已存在时不会重复生成分析。补入中间交易日会替换受影响周期的旧目标映射；修正某日归档会在同一分析事务内重算该日及后续最多 59 个完整归档日的滚动特征和相应标签。

旧版本已经产生的分析错误不会在本机审计过程中修改生产数据。部署修复后，可对最早受影响的日期执行 `collect -task analytics -date YYYY-MM-DD` 重新计算；若影响范围超过 60 个归档日，需分段覆盖。金额/行情主数据缺损需先重采，再重新封存。

采集运行记录使用任务 context 的截止时间加一分钟收尾余量作为租约。打开管理进程不会把其他活跃任务判为中断；初始化和维护只回收租约明确过期的任务。没有租约的历史运行记录不会被推断为已停止，需保留并核对后处理。

动态筛选结果包含逐日逐条件实际值和通过状态；未入选解释返回首个失败日或范围剔除原因。前端支持本地模板保存、删除、JSON 导入和复制分享。多概念成分股使用一次批量截面查询，不再逐概念访问数据库。

## 研究工作站导出

CSV 导出仅依赖 Python 标准库；Parquet 使用 Zstd 压缩并需要 `pyarrow`：

```bash
python3 -m pip install pyarrow
python3 scripts/export_research.py \
  --database data/shadowflow.db \
  --output exports/2026-08 \
  --from-date 2026-08-10 \
  --to-date 2026-08-17 \
  --format both
```

导出目录包含日期范围内的归档摘要、`daily_close`、`daily_features`、通过资格过滤的 `future_labels`、板块资金曲线和个股五分钟联合数据；数据库有分钟质检证据时一并导出 `stock_kline_quality`。导出直接以只读连接（`?mode=ro`）开启可重复读快照事务（`BEGIN`），在内存 `TEMP` 表固定经校验的导出版本集合后开启 `PRAGMA query_only = ON`，无需向 `/tmp` 复制整份多 GiB 数据库，CSV、Parquet 和 `manifest.json` 均从同一一致性读快照生成且不会改动源库。

仅导出完整清单与封存版本匹配、滚动特征来源仍有效的当前归档日。未封存、重采中、清单已变化但尚未重新封存、依赖窗口过期的日期不会混入，清单的 `excluded_dates` 列出范围内已存在但被排除的日期；范围内没有可导出的日期时直接失败。无内容变化的重复封存也会同步清单元数据。旧库被排除的日期需先完成采集/封存或修复分析，再重新导出。

日期范围对收益标签按信号日应用，目标日可以在范围之外，但信号和目标都必须是有效当前版本，`label_target_revisions` 记录实际目标的摘要。为兼容旧脚本，保留 `future_label_history` 文件名；此文件现在与 `future_labels` 同为有效当前标签，不再混入过期目标历史。`manifest.json` 同时记录归档 SHA-256、固定快照方式及各文件行数。

`--output` 必须为新目录或空目录。所有文件成功后才将同一父目录下的暂存包原子发布，失败不留下可误读的半套导出，也不覆盖已有导出；父目录需额外容纳整个暂存包。

关系维护先完整取得东方财富行业目录 `t:2` 和概念目录 `t:3`，再串行按板块读取成分，不逐个股票查询所属板块。完整板块写入当天持久化检查点；板块间隔1秒，失败不做采集层的密集重试，交给调度等待30分钟再续传。新任务每个观察日只有一个持久化任务键，旧的多次邀请会被跳过，成功后当天停止。每日4次的早晨限制已取消；48次是覆盖全天30分钟间隔的任务上限，不会因早晨几次失败阻止午休或晚上尝试。

自动任务允许在上海当天盘前（09:30之前）、午休（11:30至13:00）和收盘后（15:00至午夜）运行；非交易日全天视为休盘。单次仍最多45分钟，到下一次开盘或午夜时取消；开盘期间的到期重试移到下一个休盘窗口。跨日不继续前一天的实时观察。

成分接口是实时观察，`-task relations -date` 必须是上海当天，跨午夜结束也拒绝发布，不能用于回填任意历史日期。失败保留完整板块检查点，重启后复用，只有未完成板块重新读取；未完成板块的分页从头读取，半个板块不会标为完成。目录发生变化时重置检查点。全部完成才会原子发布基线、`added/removed` 事件和当前态，并清理临时检查点。各板块保留实际观察时间；当天跨时段续传不是同一时刻的全市场快照。历史查询只能重建本系统实际观察覆盖内的截面，漏采日期的真实增删无法事后凭当前接口补造。

所属关系只保留实际行业和题材：昨日涨停/高振幅、技术和估值筛选、指数成分、持仓、财报及交易事件标签不请求成分、不参加历史关系查询或增删差分。过滤本身不回写原始历史，不影响行情榜，也不会把口径切换记成退板。见[东财结构性所属口径](docs/EASTMONEY_STRUCTURAL_MEMBERSHIPS.md)。

质量页“板块成分关系”显示最后成功截面、最后尝试、失败原因、历史滞后、已保存板块进度和观察时间区间。`/api/v1/relations/status?as_of=YYYY-MM-DD` 只读本地，未发布进度在 `data.checkpoint` 中；成分股和个股所属板块接口也返回新鲜度。历史运行次数和增删计数保留当时记录口径；变更明细使用当前过滤口径。变更列表为空时，只有当天已有完整成功扫描才标记“无变化”；失败、未执行或无覆盖分别报告状态，日历无法确认滞后时显示未知。

## 验证

导出、备份及交易日包装脚本的回归使用临时数据库，不接触业务库。需要 Python 3.9+、Go、`sqlite3`、`gzip`、`sha256sum`；有 `dash` 时另跑一套 shell 回归，有 `pyarrow` 时额外验证 CSV/Parquet 逐值一致，CI 会安装并执行这两项：

```bash
python3 -m unittest discover -s scripts/tests -v
```

```bash
cd backend && go test ./... && go vet ./...
cd ../frontend && npm run lint && npm test && npm run build
curl http://127.0.0.1:8080/health/ready
curl -H "Authorization: Bearer $SHADOWFLOW_API_TOKEN" http://127.0.0.1:8080/metrics
```

完整业务口径和实施阶段见 [项目规划.md](项目规划.md)。
