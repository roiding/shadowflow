# 功能修复验收记录 · 2026-11-15

验收对象为基线 `fc9dd6c` 上的本地未提交工作区。原功能审计报告及其证据目录没有修改。验收期间使用临时数据库、供应商响应夹具和合成页面 API；没有开启生产采集任务，也没有用新代码打开生产数据库执行迁移。

## 最终自动化结果

| 范围 | 最终命令 | 结果 |
| --- | --- | --- |
| 后端业务与并发 | 在 `backend` 执行 `GOCACHE=/tmp/shadowflow-audit-go-cache go test -race -count=1 ./...` | 全仓通过，无竞态报告 |
| 后端静态检查 | 在 `backend` 执行 `GOCACHE=/tmp/shadowflow-audit-go-cache go vet ./...` | 通过 |
| 前端契约 | 在 `frontend` 执行 `npm run generate:api` | 通过；重复生成内容哈希不变 |
| 前端静态检查 | `npm run lint` | 通过 |
| 前端回归 | `npm test` | 110 / 110 通过，无跳过 |
| 前端类型与产物 | `npm run build`（`tsc -b && vite build`） | 通过；保留已有产物体积提示 |
| Python 导出、归档与备份 | 在项目根执行 `PYTHONDONTWRITEBYTECODE=1 /tmp/shadowflow-audit-fixes-py/bin/python -m unittest discover -s scripts/tests -v` | 88 / 88 通过，包括 CSV / Parquet 一致性及成对备份恢复 |
| 差异格式 | `git diff --check` | 通过 |

Python 使用隔离环境和 pyarrow 21.0.0。后端整仓测试与 Python 备份测试的第一轮被沙箱限制拦截：前者无法为伪上游绑定本机随机端口，后者无法调用备份 worker 的 `os.nice(10)`。没有修改测试或应用行为来绕过限制；通过工具审批在沙箱外重跑后，以上最终命令全部通过。

生成的 `frontend/src/api/schema.d.ts` 两次生成 SHA-256 均为：

```text
aa7dff2af6e5ee72442a8dc7af41f7a8fd593928b78604c91482bd495f378d62
```

没有用依赖 `git diff --exit-code` 的契约检查来要求提交本轮改动；改用生成前后内容哈希验证一致性。

## 关键行为覆盖

- 未复权标签默认隔离，只有显式诊断请求才返回 raw / legacy 价格变化；旧证据迁移和重建后仍保留。
- 交易日 horizon 不跳过缺分钟日；日历缺失、过期边界及缺失中间年度不退化成普通工作日；持久化日历窗口与导出来源核验保持一致。
- THS 股/手单位、累计边界取整、零成交桶、分钟与日总量独立、原始 OHLC 冲突，以及东财竞价修正证据均有回归。
- 累计资金与累计成交额对齐；中间不可用桶拒绝历史样本。
- 成分失败、同日成功后失败、最后成功被大量失败运行挤出摘要、午夜跨日与共享每日预算均有回归。
- 今日核心只为最终候选读行情；失败保持分数和顺序，三池并发刷新合并，宽主题自然覆盖、多标签重复贡献、分组方向分与历史分类证据均有反例回归。
- 旧或变脏的封存版本不能返回当前原始行；数据与质量证据从同一只读快照返回；导出中途失败不发布半成品。

## 页面验收（合成数据）

临时服务提供最终前端构建和固定的合成 API 响应，页面左下角标注“本地合成数据验证 · 未连接生产”。验收后服务已停止。以下数值只用于验证界面行为，不代表实际行情、成分覆盖或东方财富出口状态。

| 场景 | 观察结果 |
| --- | --- |
| 成分扫描返回 HTTP 429 | 卡片同时显示同步失败、最后成功截面 `2026-11-11`、滞后 2 个交易日、最近成功/失败运行；空变化明确标为不能作为完整依据 |
| 最终候选行情读取失败 | 候选仍显示第 1 名和 37.3 分，行情列标缺失并说明名次不变；缺行情没有被当作风险证据 |
| 尚未点击暗盘 | 请求日志中暗盘请求为 0，候选显示“默认不读取” |
| 点击一次按需暗盘，再刷新相同快照 | 暗盘请求总计 1；展示累计净额 `-123万` 和响应真实时间 `10:40:00`，不计算用日成交额作分母的占比 |

唯一的按需请求为：

```text
GET /api/v1/limit-up/stocks/000001/dark-money?trade_date=2026-11-13&at=10%3A45
HTTP 200
```

[成分质量截图](relations-quality-synthetic.png) 与 [今日核心截图](today-core-synthetic.png) 为最终构建的页面证据：

![合成场景中的成分同步状态](relations-quality-synthetic.png)

![合成场景中的行情失败与单股按需暗盘](today-core-synthetic.png)

## 尚未验证或实现的边界

1. 没有探测生产东方财富出口，无法据此确认 IP 风控是否解除。本轮完成的是失败可见、旧数据新鲜度可见和自动请求预算收紧。
2. 没有接入公司行动账本或复权因子。标签隔离通过，但当前没有合格的投资收益 label，正常训练导出应为空；未封存目标的路径极值仍未计算。
3. 已封存原始表仍每日只保留一份，旧版本摘要不是完整多版本回放。本轮通过 409 明确拒绝不能物化的旧原始版本。
4. 没有执行生产迁移、历史标签重算或可疑成分记录清洗。旧证据转存和字段迁移必须在部署时先用备份副本评估时间与空间。
5. 规则评分没有验证收益有效性；本轮没有训练模型，也没有调整日 K / 五分钟 K 缓存周期。

## 2026-11-15 追补：休盘重试与板块续传

用户要求失败后可在当天所有休盘窗口继续尝试，并支持断点续传。此次变更后重新执行后端整仓 `go test -race -count=1 ./...` 与 `go vet ./...`，全部通过；前端重新生成契约、lint、110 项测试和构建全部通过，契约重复生成哈希不变。Python 脚本此次未修改，88 项结果沿用前一轮；新检查点的持久化与事务行为由以下 Go 回归覆盖。

- `TestRelationResumeAfterRestartSkipsCompletedBoardsAndPublishesOnlyWhenComplete`：第一个板块保存、第二个模拟 HTTP 429 失败；关闭并重新打开数据库后只请求第二块和后面的概念，第一块原始观察时间保留；全部完成后才出现成功截面，并清理临时检查点。
- `TestRelationCatalogFailureDoesNotFetchAnyConstituents`：两类目录尚未完整时零成分请求。
- `TestRelationCheckpointBoardWriteIsAtomicAndIncompleteScanCannotStage`：第二个成员无效时整块事务回滚，不保存部分成员或完成标记；未完成检查点不能进入发布 stage。
- `TestRelationCheckpointInvalidatesChangedCatalogAndNeverReusesAnotherDate`：目录改变或进入下一观察日不复用旧结果。
- `TestRelationCheckpointSurvivesLeaseRecoveryAndGuardsConcurrentOwners`：重启恢复过期运行后进度仍在；两个运行不能同时拥有检查点，旧所有者不能覆盖新所有者。
- `TestRelationExecutionDeadlineUsesAllShanghaiClosedWindows`、`TestFailedDailyRelationJobPersistsItsNextClosedWindow`：盘前、午休、晚间允许尝试；到开盘/午夜截短；失败30分钟后的目标落在交易时段时持久化到11:30或15:00，跨午夜不重试旧观察日。
- `TestRelationWindowIsWholeDayOnExchangeHoliday`、`TestRelationSuccessStopsLaterAttempts`：非交易日全天可尝试，当天成功后不再采集。
- `TestLegacyRelationInvitationsDoNotCreateDuplicateScans`：旧多次邀请不触发重复扫描。
- `TestRelationStatusExposesUnpublishedResumeProgress`：状态 API 返回已保存板块数和成员数，未发布进度不会升级为成功新鲜度。
- `TestFetchBoardConstituentsRejectsChangedOrUnderreportedTotals`：分页总数变化、实际原始行数多于声明总数时拒绝成分结果。

页面用合成数据验证“已保存 1 / 3 个板块、123 条关系”与失败原因同时可见，明确说明未完成板块继续、全部完成才发布，以及不同板块的观察时间可能不同。临时服务已停止；未探测生产东财，也未执行生产迁移。断点续传不能解除 IP 风控或保证接口必然恢复。

![合成数据中的成分续传进度](relations-checkpoint-synthetic.png)
