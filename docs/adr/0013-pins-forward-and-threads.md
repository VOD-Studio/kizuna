# ADR-0013：置顶快照、转发标记与话题线程

- **状态**：已采纳
- **日期**：2026-12-24

## 决策

在不引入多主状态或分叉序号的前提下，为联邦房间补充置顶、转发标记与话题线程三类富消息能力，全部向后兼容 v1：

### 1. 置顶（`ext.pin`，`kizuna.room.pins`）

- 复用房间状态全量快照路径（ADR-0015）：新增持久化事件 `kizuna.room.pins`，携带当前置顶联邦消息 ID 列表的全量快照（`message_ids`）。
- 仅群房间支持，由任一站点具备 `owner` 或 `admin` 角色的成员发起，持有方校验权限与目标消息存在性后定序；重放旧事件绝不回滚新列表。
- 已置顶消息被撤回（`kizuna.message.redact`）时，持有方自动将它从置顶列表移出并定序新的 `kizuna.room.pins` 快照广播给各参与站点。
- 未协商 `ext.pin` 的对端展示 `fallback_text`。

### 2. 转发标记（`ext.forward`）

- 转发语义为「复制内容并在目标房间新发一条消息，媒体由转发方站点重新托管」，避免跨房间暴露原房间权限或源站地址。
- 消息内容（`TextMessageContent`、`MediaMessageContent`、`StickerContent`）新增可选字段 `forwarded`：`{"original_sender_name": "<显示名>", "original_sent_at": "<RFC3339>"}`。
- `forwarded` 仅携带原发送者显示名与原始时间，**严禁携带任何联邦地址**；边车校验并透传。未协商 `ext.forward` 的对端以 `fallback_text` 降级展示。

### 3. 话题线程（`ext.thread`）

- 房间仍严格保持单一全局递增序号 `seq`；话题线程仅作为站点侧聚合视图，消息内容新增可选 `thread_root`（指向同一房间内根消息的联邦 ID），适配接口 `WriteMessageRequest` / `MessageRecord` 同步增加可选 `thread_root_federation_id`。
- 持有方在定序前校验 `thread_root` 属于同一房间、存在且未被撤回；指向其他房间或不存在的根消息一律拒绝。
- 本轮不按话题线程分别维护已读水位。未协商 `ext.thread` 的对端将 `thread_root` 降级为普通 `reply_to` 引用回复。

## 放弃的备选

- **转发保留原发送者联邦 ID 或跨房间媒体引用**：会向陌生房间暴露原发送者身份，且源房间媒体可能无权拉取。
- **每个话题线程独立维护序号序列**：大幅增加补发、可见窗口与已读水位复杂度。

## 影响

- 所有字段均为可选新增，兼容既有 v1 边车与站点。
