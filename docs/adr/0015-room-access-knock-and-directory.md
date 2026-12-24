# ADR-0015：房间状态快照、准入策略、公开加入、入群申请与房间目录

- **状态**：已采纳
- **日期**：2026-12-24

## 决策

建立统一的「持有方校验后定序的房间状态全量快照」路径，并以群资料、准入策略、置顶（ADR-0013）作为消费者；在此基础上提供公开加入、入群申请审批与面向白名单对端的房间目录。

### 1. 房间状态全量快照路径

- `kizuna.room.update`（能力 `core.room.profile`）携带群资料全量快照（`name`、`topic`、`avatar_media_id`）；`kizuna.room.access`（能力 `core.room.access`）携带准入策略全量快照（`join_rule`、`listed`、`bot_admission`）。
- 任一站点具备 `owner` 或 `admin` 角色的活跃成员均可发起，镜像方经 `submit` 提交给持有方校验权限后定序；私聊房间一律拒绝。
- 边车与适配接口 `PUT /rooms/{room_id}/state` 均按类别单调比较 `seq`，重放旧事件或旧快照绝不回滚新状态。
- `kizuna.room.invite` 的 `room` 对象同步携带当前群资料与准入策略，新加入站点创建镜像房间时立即可见，无需回放历史。

### 2. 入群规则（`join_rule`）与公开加入

- `join_rule` 取值 `invite`（默认）、`knock`、`public`。
- `public` 模式下，白名单对端站点的用户可直接向持有方提交 `kizuna.member.join`（由持有方校验白名单、未屏蔽、非成员及 `bot_admission` 后定序），加入点即为该 `join` 事件的 `seq`。
- `invite` 模式下直接提交 `kizuna.member.join` 被持有方拒绝（`403 PERMISSION_DENIED`）。

### 3. 入群申请与审批（`knock`）

- `knock` 模式下，非成员经 `POST /_kizuna/v1/rooms/{room}/knock` 向持有方提交申请；同一用户对同一房间只保留一份待审申请（重复提交幂等合并）。
- 持有方边车持久化待审申请并通过适配接口 `POST /rooms/{room_id}/knocks` 推送给持有方站点管理员；管理员审批结果通过发件箱 `kizuna.room.knock.decision` 驱动：
  - 批准：持有方自动定序普通 `kizuna.room.invite` 并按既有可见窗口投递。
  - 拒绝或到期超时：持有方经 `POST /_kizuna/v1/knocks/result` 通知申请方边车并推送给申请方站点，**不占房间序号**。

### 4. 房间目录（`ext.directory`）

- 持有方提供 `GET /_kizuna/v1/directory`，仅向白名单对端返回 `listed: true` 且活跃的群房间列表（`room_id`、`name`、`topic`、`avatar_media_id`、`member_count`、`join_rule`、`bot_admission`）。
- 目录**严禁跨站转发**：边车只返回本站持有的公开房间；站点经本地接口 `GET /local/v1/directory?peer=<domain>` 按指定对端查询。

## 放弃的备选

- **增量补丁式房间元信息事件**：跨站重放或部分丢弃时容易出现字段漂移，全量快照配合单调 `seq` 更简单可靠。
- **跨站汇聚转发目录**：破坏闭环白名单边界，容易泄露非直接白名单站点的房间列表。

## 影响

- 所有新增端点与适配接口字段均为 v1 向后兼容扩展。
