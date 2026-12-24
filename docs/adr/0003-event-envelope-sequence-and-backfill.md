# ADR-0003：事件信封、序号与补发

- **状态**：已采纳
- **日期**：2026-12-10
- **关联议题**：#1、#2

## 决策

所有持久化联邦事件使用统一 JSON 事件信封，由持有方按房间分配无空洞单调递增序号，并通过批量投递与按序号补发保证最终一致且不丢不重。

### 事件信封结构

| 字段 | 类型 | 生成方 | 约束 |
|---|---|---|---|
| `id` | string | 来源边车 | `<ulid>@<origin_domain>`，全局唯一，全链路幂等键 |
| `type` | string | 来源边车 | 命名空间化事件类型，如 `kizuna.message.text` |
| `room` | string | 创建者分配 | `<ulid>@<creator_domain>`，联邦房间唯一标识，不随归属移交改变（ADR-0016） |
| `sender` | string | 来源边车 | `<name>@<origin_domain>`，事件发起用户联邦地址 |
| `origin_ts` | int64 | 来源边车 | 事件产生时的 UTC 毫秒时间戳 |
| `seq` | int64 | 仅持有方 | 房间内从 `1` 起严格递增、无空洞；镜像方提交时省略或为 `0` |
| `txn_id` | string | 发送方站点 | 发送方幂等与回声确认键；仅对提交者所在站点有意义 |
| `content` | object | 来源边车 | 随 `type` 变化的结构化负载 |
| `fallback_text` | string | 来源边车 | **必填**纯文本摘要，未知类型或未协商能力时展示 |

### 序号分配与幂等

- 持有方在单事务内完成 `(room, sender, txn_id)` 去重检查与 `seq = last_seq + 1` 分配；事务回滚不得消耗序号。
- 重复提交同一 `(room, sender, txn_id)` 返回已定序的原始事件，不得分配新序号。

### 投递、缺口检测与补发

- **实时批量投递**：持有方通过 `POST /_kizuna/v1/events/deliver` 按单房 `seq` 升序推送房间事件；用户级生命周期事件（`room=""`、`seq=0`，如 `kizuna.user.profile` / `kizuna.user.deleted`）由来源方直接投递给有共同房间的白名单对端并按 `id` 幂等去重，不进入房间补发序列。
- **缺口检测**：镜像方按房间维护 `last_contiguous_seq`。收到 `seq == last_contiguous_seq + 1` 直接落盘推进；收到 `seq <= last_contiguous_seq` 按 `id` 幂等忽略；收到 `seq > last_contiguous_seq + 1` 立即触发补发。
- **按序号补发**：镜像方在缺口检测或宕机重启后调用 `GET /_kizuna/v1/rooms/{room}/backfill?after=<last_contiguous_seq>&limit=<n>` 分页追平，直至返回 `has_more: false`。
- **瞬态通道隔离**：`typing` 与 `presence` 经 `POST /_kizuna/v1/ephemeral` 传输，不分配 `seq`、不落库、不重试、不补发。

## 放弃的备选

- **按时间戳拉取缺口**：跨机时钟偏移与同毫秒并发事件会导致漏拉或死循环。

## 影响

- 持有方必须永久（或按房间归档策略）保留事件日志，以响应参与方任意时刻的补发请求。
- 站点适配层只需按 `federation_id` 幂等，即可安全承受重复投递与补发重叠。
