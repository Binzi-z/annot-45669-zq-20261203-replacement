# rentalquote — 器材租赁固定版本选价后端

用 Go 实现的本机服务：在**不可变固定报价版本**与**版本化周度次数账**之上，
为一段连续租期求满足全部状态约束的最小应付方案（整数分），并提供可独立回放的
报价依据、事务化下单与基于原快照的订单核算。

## 领域与约束

- 租期为整数日连续区间 `[start, start+duration)`，方案由若干**连续分段**恰好覆盖。
- 每个固定分段（`Offering`，带固定编号）有：所属组、天数、整数分价格、套餐有效期闭区间。
- 状态约束（`Rules`）：
  - 套餐有效期：分段必须在其有效期内开出；
  - 前后衔接：分段首尾相接，不允许空隙或越界；
  - 同组累计次数：每组在一个方案内出现的分段数受 `GroupCap` 限制；
  - 跨组搭配：互斥组对（`Incompatible`）不得在同一方案同时出现。
- 周度次数账（`Ledger`）：按周（7 天整数日，`WeekOf` 用欧几里得整除稳定划分，支持负日编号）
  给出已确认次数；**只有完全落在同一周内的分段可抵扣**，跨周边界分段恒为付费。
  每笔抵扣只能使用一次，按条目编号升序确定性地落到具体账目条目。
- 优化目标（字典序）：① 应付整数分最小 → ② 分段数最少 → ③ 固定编号序列字典序。
  可抵扣时同时枚举“抵扣/不抵扣”两条迁移，使有限次数可以留给同周更贵的分段。

## 求解与回放

- `engine.go`：按 `(位置, 累计状态)` 全局建表、位置升序推进的动态规划。
  状态键为定长字节串：各组是否使用、各组累计分段数、**当前周**已抵扣计数
  （跨入新周自动清零，状态空间与周数解耦）。路径上增量维护编号序列键，
  使第三级排序退化为 O(1) 字符串比较。
- `oracle.go`：独立的 DFS 穷举参考实现，枚举全部可行分段方案与全部合法抵扣子集，
  测试中与 DP 引擎逐实例比对（费用、编号序列、可行性）。
- 每份报价（`Quote`）内嵌完整快照与 `Trace`（含两个版本指纹、全部固定分段/规则/
  账目条目、逐段决策与状态统计），仅凭报价单即可在任意进程独立回放核对。

## 版本化与事务

- 报价版本（`Catalog`）与次数账视图（`Ledger`）均为不可变快照，内容经规范化
  SHA-256 生成指纹；每次修改产生递增新版本，旧版本永久保留。
- 报价绑定生成时的双版本视图。确认时若报价版本或次数账视图已不是最新
  （规则被改、或次数被另单消耗），返回 `ErrVersionStale`（HTTP 409）。
- 下单为 **预留 → 提交** 事务：预留即占用余额并产生新次数账版本；
  预留失败零变更；`Rollback` 按笔恢复并产生新版本，每笔预留只能终结一次。
- 订单（`Order`）内嵌报价时的完整 `Catalog`/`Ledger`/`Quote` 快照，
  无论后续规则如何修改，旧订单始终能用原快照重新求解核算（`ReconcileOrder`）。

## 局部规则更正

`incremental.go` 的 `IncrementalSolver` 缓存 DP 表：

- `DiffCatalog` 区分纯价格更正（`ChangePriceOnly`）与结构变更
  （编号/天数/有效期/分组/上限/互斥变化，`ChangeStructural`）。
- 纯价格更正：定位含变更编号分段的最早起始位置作为切点，切点之前的状态整体复用，
  之后重新展开；切点不晚于租期起点时等价全量。结构变更一律全量重算。
- 每次局部重算都附带一次同输入全量重算做双跑核对（不一致即 panic），
  统计 `ReusedStates / RecomputedStates / RecomputedSegments / FromPosition`。

## HTTP 接口（本机服务）

```
GET  /healthz
POST /catalogs                     发布不可变报价版本
POST /ledgers                      发布次数账新视图；GET /ledgers?version=N
POST /quotes                       生成绑定双版本视图的报价单
GET  /quotes/{token}               读取报价
GET  /quotes/{token}/replay        独立回放核对
POST /reservations                 预留次数（{"quoteToken": "..."}）
POST /reservations/{id}/commit     提交预留生成订单
POST /reservations/{id}/rollback   回滚预留
POST /orders                       一步式确认（预留+提交）
GET  /orders/{id}                  读取订单（内嵌快照）
GET  /orders/{id}/reconcile        用原快照核算
POST /scenario                     完整场景脚本
POST /scenario/sample              task/sample.json 风格剧本
```

启动：

```
go run ./cmd/rentalquote -addr 127.0.0.1:8080 -state data/state.json
```

`-state` 可选；给定后状态原子落盘（tmp+rename），进程重启后报价与订单仍可回放核算。

场景脚本事件：`quote`、`confirm`、`competing-confirm`、`reserve`、`commit`、
`rollback`、`patch-prices`、`replace-catalog`、`consume-credits`、`replay`、`reconcile`。

## 测试

```
go test ./...              # 全量（约 15s）
go test -run TestExhaustiveAgainstOracle -v   # 400 随机小实例 DP vs 穷举
go test -run TestLargeInstanceCorrectionStats -v  # 大实例局部更正统计
```

覆盖点：

- 穷举核对交叠搭配（互斥+同组上限）、额度不足、跨周时段边界、次级排序；
- 报价后改规则 / 竞争消耗次数的版本冲突、重新报价后确认；
- 预留失败零变更、显式回滚后次数恢复、重复回滚被拒；
- 旧订单在多次规则变更后仍按原快照核算、状态落盘重建后回放一致；
- 大型实例（60 天、12 个固定编号）上一次局部价格更正实际重算的区段与状态数，
  并与全量重算方案双跑核对。
