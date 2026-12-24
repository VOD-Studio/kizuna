# ADR-0010：机器人成员标识、机器人准入、结构化提及与流式草稿

- **状态**：已采纳
- **日期**：2026-12-24

## 决策

在坚持房间归属制（ADR-0001）与协议中立的前提下，使站点可将 AI 助手或自动化程序作为受控成员接入联邦房间；边车本身不调用任何模型。

### 1. 机器人成员标识与机器人准入（`core.bot`、`core.room.access`）

- 站点可在本地用户资料与成员记录中标记 `is_bot: true`；标识随 `GET /users/{user}/profile`、`kizuna.user.profile`、`kizuna.room.invite` 与 `kizuna.member.join` 传播，对端影子用户持久化并展示 `is_bot`。
- 房间准入策略（`kizuna.room.access`，详见 ADR-0015）包含 `bot_admission` 布尔字段，默认 `false`。持有方在 `bot_admission: false` 的群房间拒绝邀请或加入机器人成员（返回 `403 PERMISSION_DENIED`）。
- 仅在发起邀请/加入校验时，白名单对端允许通过 `GET /_kizuna/v1/users/{user}/profile` 查询机器人账号的公开资料（人类非共房用户仍返回 `403`），保证持有方在定序前可靠判定目标是否为机器人。
- 跨站私聊不受房间级 `bot_admission` 约束，仅受接收方 `allow_federated_dm` 隐私开关与共同联邦房间规则约束。

### 2. 结构化提及与 `@全体` 校验（`core.mention`）

- `kizuna.message.text` 与 `kizuna.message.media` 新增可选字段 `mentions`：`{"users": ["alice@site-a.example"], "room": false}`，不依赖正文字符偏移，避免不同客户端富文本格式错位。
- `mentions.room == true` 由持有方按角色校验，仅群主与管理员允许；普通成员发起时拒绝（`403 PERMISSION_DENIED`）。
- 接收方边车将 `mentions.users` 解析为本地用户或影子用户映射并透传给站点；编辑消息时 `mentions` 整体替换，由边车比对前版计算 `added_users` / `added_room` 交给站点，避免重复打扰。
- 未协商 `core.mention` 的对端丢弃 `mentions`，正文原样可读。

### 3. 流式草稿（`core.draft`）

- 瞬态通道新增 `kizuna.ephemeral.draft`（`txn_id`、`rev`、`body`、`ttl_ms`、`cancelled`），沿用瞬态通道路由（镜像方 → 持有方 → 其余参与服务器），不分配 `seq`、不持久化、不补发。
- 每帧携带累计全文与按 `txn_id` 单调递增的 `rev`，接收方仅保留最大 `rev`，乱序或丢帧不影响收敛；`cancelled: true` 或 `ttl_ms` 到期清除草稿。
- 边车按配置节流（`tuning.draft_max_fps`，默认 `4` 帧/秒，合并多余帧）并限制全文上限（`tuning.draft_max_bytes`，默认 `16 KiB`，超出后停发草稿）。
- 适配接口 `WriteMessageRequest` 新增可选 `txn_id`，站点据此在最终消息到达时取代同发送者同 `txn_id` 的草稿。未协商 `core.draft` 的对端只收到最终持久化消息。

## 放弃的备选

- **边车内置模型推理或代理 LLM API**：打破边车中立边界并引入外部凭据和延迟。
- **按逐字增量（delta）传输草稿**：瞬态通道不重试不补发，丢包会导致正文永久错乱。
- **按消息区间维护偏移量提及**：各站点 Markdown/纯文本渲染差异大，字符索引极易偏移。

## 影响

- 所有字段与事件均在 v1 内可选增量扩展，旧版边车与站点无需停机即可互通。
