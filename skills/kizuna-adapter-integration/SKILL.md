---
name: kizuna-adapter-integration
description: Use when integrating an existing chat site backend (any language) with the Kizuna federation sidecar by implementing Adapter API v1, wiring local sidecar calls, verifying with `kizuna conformance --format json`, and preparing sidecar deployment.
---

# Kizuna 站点适配接入指南

本技能用于指导 AI 在任意语言/框架的目标聊天站点仓库中，从零实现 Kizuna 适配接口 v1、接线本机边车，并通过黑盒一致性测试套件 `kizuna conformance` 验收。

## 开始前先读权威契约

- 精简全局手册：Kizuna 仓库根目录 `llms.txt`
- 完整 HTTP 契约：`api/adapter/v1/openapi.yaml`
- Go 站点直接引用零依赖类型包：`go get github.com/VOD-Studio/kizuna/adapter/v1`
- 参考实现（全套 50 项用例全绿）：`conformance/refsite/`

## 实施步骤

### 第 1 步：盘点目标站点数据模型与约束

在写代码前先核对目标站点的 5 个关键点，把不兼容项暴露在最前面：

1. **本地用户 ID 格式**：Kizuna 联邦用户地址固定为 `<local_user_id>@<site_domain>`，`local_user_id` 只能包含 `[A-Za-z0-9._-]`（长度 1–64）。若站点主键含非法字符，需映射稳定的合法用户名或编码 ID。
2. **影子用户隔离**：确认站点用户表能否增加 `is_shadow` / `can_login` / `federation_id` / `anonymized` 字段，并在**所有登录、签发 Token、密码重置、建房、邀请入口**拒绝 `is_shadow = true` 或 `can_login = false` 的账号。
3. **房间归属与只读归档**：房间表增加 `federated`、`federation_room_id`（唯一索引）、`federation_role`（`none`/`owner`/`mirror`）、`owner_domain`、`read_only`、`predecessor_federation_room_id`、`successor_federation_room_id`。`owner_domain` 可能因归属移交改变，不得由 `federation_room_id` 的域名推断。镜像房间退出联邦后置 `read_only = true`，禁止任何本地或远端写入。
4. **消息与事务 ID**：消息表增加 `federation_id`（唯一索引）、`federation_seq`、`txn_id`（与 `room_id` 联合唯一索引）、`reply_to_federation_id`、`edited`、`redacted`。
5. **用户隐私开关**：用户设置表提供 `allow_federated_dm`（默认 `true`）、`share_read_receipts`、`share_presence`。

### 第 2 步：设计发件箱与幂等去重表

1. **发件箱表（`kizuna_outbox`）**：
   - 使用自增整数主键作为单调递增 `cursor`（转十进制字符串返回，严禁使用可能倒退的时间戳或无序 UUID）。
   - 字段覆盖：`cursor`、`event_id`（全局唯一）、`event_type`、`local_room_id`、`federation_room_id`、`actor_local_user_id`、`txn_id`、`occurred_at`、`payload`（JSON）、`fallback_text`。
   - **事务铁律**：站点在联邦房间内执行本地用户操作（发消息、开启/退出联邦、邀请、加入/离开、编辑/撤回/反应/投票、已读推进、资料更新、账号注销、治理）时，必须在**同一数据库事务**内写业务表和 `kizuna_outbox`。
2. **代写幂等事件表（`kizuna_applied_events`）**：
   - 记录边车代写传入的 `edit_federation_id`、`redact_federation_id`、`event_federation_id`（成员变更/反应/匿名化），重复投递直接返回既有状态，**绝不回滚已前进的状态，且绝不写入 `kizuna_outbox`**。

### 第 3 步：按阶段实现适配接口（内网挂载，强制 Bearer 鉴权）

先挂载统一的常量时间 Bearer 鉴权中间件（缺失或错误一律返回 `401` + `{"error":{"code":"UNAUTHORIZED","message":"...","retryable":false}}`），再按以下阶段逐层落地：

- **阶段 A — 核心闭环（先只声明 `["core.text"]`）**
  - `GET /capabilities`、`GET /outbox`（含 `wait` 0–30s 长轮询）
  - `PUT /shadow-users`、`GET /shadow-users`、`GET /shadow-users/{federation_id}`
  - `PUT /mirror-rooms`、`GET /mirror-rooms`、`GET /mirror-rooms/{federation_room_id}`
  - `POST /rooms/{room_id}/messages`、`GET /rooms/{room_id}/messages`、`POST /rooms/{room_id}/messages/ack`
  - `PUT /rooms/{room_id}/members/{federation_user_id}`（注意 `<local_user_id>@<site_domain>` 必须解析到本地用户，不可建影子用户）
  - `GET /users/{local_user_id}`、`GET /rooms`、`GET /rooms/{room_id}`、`GET /rooms/{room_id}/members`
  - `PUT /rooms/{room_id}/federation`、`POST /rooms/{room_id}/invitations`
- **阶段 B — 富消息与媒体代理**（按实现追加 `core.media`、`core.reply`、`core.edit`、`core.redact`、`ext.reaction`、`ext.sticker`、`ext.pat`、`ext.poll`）
  - `GET /media/{media_id}`（返回原始字节与准确 `Content-Type`；若支持视频播放建议支持 HTTP `Range` 返回 `206` 与 `HEAD`）
  - `kizuna.message.media` 入站须遍历完整 `items[]` 数组并持久化全部媒体条目，不可仅取 `items[0]`
  - `PATCH /rooms/{room_id}/messages/{federation_id}`（已撤回消息返回 `409 CONFLICT`）
  - `POST /rooms/{room_id}/messages/{federation_id}/redact`（**强制清除正文与 `fallback_text` 并置 `redacted: true`**）
  - `PUT /rooms/{room_id}/messages/{federation_id}/reactions`（支持可选嵌套 `media` 对象承载自定义图片表情，`emoji` 仍为聚合与移除规范键）
  - 确保 `POST /rooms/{room_id}/messages` 在被引用消息缺失时正常落盘降级，不返回 404/400。
- **阶段 C — 跨站私聊与实时状态**（追加 `core.dm`、`core.read`、`core.ephemeral`）
  - `POST /direct-messages`（按 `txn_id` 幂等，影子用户返 `403 SHADOW_USER_FORBIDDEN`）
  - `PUT /rooms/{room_id}/read-receipts`（水位单调递增，小于当前值时保持原值）
  - `POST /rooms/{room_id}/ephemeral`（推送给在线前端并返回 `204`，不落盘、不写发件箱）
- **阶段 D — 治理、注销与退联邦**（追加 `core.governance`）
  - 成员变更支持 `kick`、`mute`（含 `muted_until`）、`unmute`、`role`，且在站点发言入口拦截 `!active` 或有效禁言中的成员
  - `POST /shadow-users/{federation_id}/anonymize`（昵称置「已注销用户」、清空头像、简介与 `badges`，历史消息保留）
  - 站点可在 `GET /users/{local_user_id}` 与 `kizuna.user.profile` 携带自定义展示标签 `badges`（最多 4 个，每条 1–32 字节），对端经 `PUT /shadow-users` 持久化并仅作展示，不作为跨站鉴权依据
  - `DELETE /rooms/{room_id}/federation`（带 `actor_local_user_id` 写发件箱；不带则视为边车代执行归档，镜像房间置 `read_only: true` 且不写发件箱）
- **阶段 E — 房间状态快照与机器人准入**（按实现追加 `core.room.profile`、`core.room.access`、`ext.pin`、`ext.directory`、`core.bot`、`ext.bot.commands`）
  - `PUT /rooms/{room_id}/state`（按 `seq` 单调应用群资料 `profile`、准入策略 `access` 与置顶列表 `pins` 全量快照，重放旧 `seq` 绝不回滚，严禁回流发件箱）
  - `PUT /mirror-rooms` 与 `GET /rooms/{room_id}` 支持持久化 `topic`、`avatar_url`、`avatar_media_id` 与 `access`
  - `POST /rooms/{room_id}/knocks`（待审入群申请，按 `knock_id` 去重，不建影子用户）与 `POST /knock-results`（申请被拒绝或过期），均返回 `204`；审批时写 `kizuna.room.knock.decision` 发件箱事件。未实现前不要在群设置里开放 `knock`
  - `GET /users/{local_user_id}`、`PUT /shadow-users` 与房间成员支持 `is_bot` 机器人标识往返
  - `GET /users/{local_user_id}/commands?local_room_id=<id>`（声明 `ext.bot.commands` 时）：返回本站机器人在该房间接受、普通成员可用的命令；不是机器人返回空数组
- **阶段 F — 提及、流式草稿、转发与话题线程**（按实现追加 `core.mention`、`core.draft`、`ext.forward`、`ext.thread`）
  - `POST /rooms/{room_id}/messages` 与 `PATCH /rooms/{room_id}/messages/{federation_id}` 支持读取边车解析后的 `resolved_mentions`（编辑时按 `added_users` / `added_room` 决定通知，避免重复打扰）
  - `POST /rooms/{room_id}/ephemeral` 支持 `kind: "draft"`（按 `rev` 单调保留最大帧，`cancelled` 或 `ttl_ms` 到期清除）；`POST /rooms/{room_id}/messages` 按 `txn_id` 取代同发送者的草稿
  - `POST /rooms/{room_id}/messages` 持久化 `thread_root_federation_id` 与 `forwarded`（转发消息不含联邦地址，媒体由转发方重新托管）

- **阶段 G — 内容上限拒绝回调与文件/语音媒体扩展**（按实现追加 `core.media.file`、`core.media.voice`）
  - `POST /rooms/{room_id}/messages/reject`（可选，接收持有方永久拒绝如 `CONTENT_TOO_LARGE` 的错误码与原因，按 `txn_id` 幂等返回 `204`，不回流发件箱）
  - `kizuna.message.media` 的 `items[]` 支持 `kind`（`image`/`video`/`audio`/`voice`/`file`）、`name`、`duration_ms`、`waveform`、`sha256`、`thumbnail` 及超限拒收占位 `unavailable` / `unavailable_reason`（保留文件名与大小展示占位卡片，不影响同消息其他合规条目）

- **阶段 H — 归属移交与续建**（按实现追加 `core.room.transfer`、`core.room.continuation`）
  - `PUT /rooms/{room_id}/federation` 支持已联邦房间在 `owner` 与 `mirror` 间切换：保留本地房间 ID、历史与成员，同事务写 `kizuna.room.federated`
  - `POST /rooms/{room_id}/continuation`（按 `federation_room_id` 幂等，只复制活跃本地成员，操作者为群主）与 `PUT /rooms/{room_id}/successor`（归档并引导，不写发件箱）
  - 群设置界面：持有方群主可发起移交；镜像房间在持有方长期离线时可发起续建；归档房间展示前往续建房间的入口

- **阶段 I — 机器人卡片与站点功能**（按实现追加 `ext.card`、`ext.bot.functions`）
  - `kizuna.ext.card.create` 的 `content` 原样保存，包括委托操作确认卡的 `require_origin_admin`。发送者可能是本站自己的机器人，联邦地址为 `<local_user_id>@<site_domain>`，归在该机器人名下，不建影子用户。边车之后用 `PATCH /rooms/{room_id}/messages/{federation_id}` 整份替换为带 `result` 的内容，不显示“已编辑”
  - `GET /users/{local_user_id}` 返回 `is_site_admin`；影子用户恒为 `false`
  - 前端 `npm i @violetjs/kizuna`，用 `<kizuna-card>` 显示，不要自己拼界面；答复时在同一事务里核对登录状态并写 `kizuna.ext.card.answer` 发件箱事件，撤回与收回调用边车的 `POST /local/v1/cards/{card_id}/withdraw`、`/revoke`
  - 想让对端机器人使用本站功能，同时声明 `ext.card` 与 `ext.bot.functions`，实现 `GET /bot-functions`。例如 `{"builtins":["member.mute"],"approval":["member.mute"],"items":[]}` 只开放禁言供申请，同时允许普通成员发起单次审批。不声明扩展，或清单里 `builtins` 为空或省略，均不开放内置功能。只列站点能正确应用的标准操作：`member.kick`、`member.mute`、`message.redact`、`room.update`、`room.pins`
  - `approval` 与 `delegation` 都只能从 `builtins` 选；后者仅允许持有方授权时另行勾选委托，不代表来源站管理员已经获权
  - 自定义功能放在 `items`（无则为 `[]`），可带纯文本 `category`。实现 `POST /bot-functions/{name}/preview` 与 `/execute`：确认者须为本站真人用户，两者均以 `actor_local_user_id` 走站点原有的权限检查，预览无改动，执行按 `call_id` 幂等

### 第 4 步：对接边车本地接口（站点 → 边车 `8449`）

- 写发件箱提交事务后，可选异步调用 `POST /local/v1/outbox/push` 唤醒边车降低延迟（失败忽略，`/outbox` 长轮询保底）。
- 群管理员点击「开启联邦 / 退出联邦」时调用 `POST /local/v1/rooms/{id}/federate` 或 `/unfederate`。
- 用户加入对端公开群（`join_rule: public`）时调用 `POST /local/v1/rooms/join`：镜像房间与成员都由边车经适配接口写回，站点只需跳转到返回的 `local_room_id`；已有镜像房间时也可以像普通入群一样写 `kizuna.member.join` 发件箱事件。
- 用户申请加入需审批的群（`join_rule: knock`）时调用 `POST /local/v1/rooms/knock`，保存返回的 `knock_id` 以便匹配之后的 `POST /knock-results`；获批时会像被邀请一样出现镜像房间与成员。
- 需要「发现对端群」界面时声明 `ext.directory` 并调用 `GET /local/v1/directory?peer=<域名>`，按返回的 `join_rule` 接 `rooms/join` 或 `rooms/knock`；目录按对端逐个查询，不要把 A 的结果展示给 B。
- 输入框里提示远端机器人的命令时调用 `GET /local/v1/rooms/{id}/members/{federation_id}/commands`，由站点后端代理并短时缓存；`409 CAPABILITY_UNSUPPORTED` 表示对端不提供，界面不显示即可。
- 本站机器人要在对端做事时，用 `PUT /local/v1/bots/{local_user_id}/peer-grants` 申请，获准后用 `POST /local/v1/rooms/{id}/bot-calls` 执行；申请与确认的卡片由对端持有方生成，本站机器人不用自己发消息征求确认。
- 分开看机器人授权 `granted` 和发话人资格 `ask`。允许例外时传 `request_approval: true` 与 `revision`，`operator_local_user_id` 只从真实的本站站长身份取得。`approver` 非空时先等对端审批，再等本人确认。旧对端未声明的权限、委托或操作均不能靠域名或内置功能名推断。
- 查询本站机器人的授权返回 `can_release: true` 后，可用 `POST /local/v1/bots/{local_user_id}/peer-grants/release` 交还选定功能（`functions` 非空，`peer` 或 `local_room_id` 二选一）。全站和单群直接授权分别交还；撤回待答复的申请仍用 `DELETE /local/v1/bots/{local_user_id}/peer-grants`。
- 对端机器人申请本站的权限时，未声明 `ext.card` 的站点只会看到一条文字，站长在边车自带的授权页面处理。想给站长一个入口，就在后台放一个按钮，由后端调用 `POST /local/v1/bot-grants/link` 后跳转到返回的一次性地址；不要缓存或记录该地址。
- 群主移交房间、为失联持有方的房间续建、归档旧房间时，写发件箱事件 `kizuna.room.transfer` / `kizuna.room.continue` / `kizuna.room.tombstone`，或调用 `POST /local/v1/rooms/{id}/transfer`、`/continue`、`/tombstone` 以便立即拿到错误提示；二者选其一，不要重复。
- 用户发起跨站私聊时调用 `POST /local/v1/direct-messages`（若边车返回 `403 DM_FORBIDDEN`，向用户提示无共同房间或对方关闭私聊）。
- 正在输入 / 在线状态可调用 `POST /local/v1/ephemeral`（不要传任何离线时间字段）。
- 前端渲染远端图片、视频、贴纸、自定义表情、头像时，既可使用边车写入的签名代理 `url`，也推荐由站点后端同源代理携带 `Authorization: Bearer <shared-secret>` 转发到 `/local/v1/media/{media_id}`（支持 `Range` 206 流式播放且永不过期）。
- 需立即同步远端陈旧头像或昵称时，可调用 `POST /local/v1/profiles/refresh`（可选传入 `federation_id`）；常规场景边车也会按 `tuning.profile_refresh_ttl` 自动定时刷新。

### 第 5 步：用 `kizuna conformance` 闭环验收

每完成一个阶段，启动目标站点测试实例并运行黑盒套件，直接解析 JSON 报告中的 `results[].status == "fail"` 与 `reason` 循环修复：

```bash
kizuna conformance \
  --target http://127.0.0.1:8080/adapter/v1 \
  --secret "$KIZUNA_ADAPTER_SECRET" \
  --room-id <local-room-id> \
  --local-user-id <local-user-id> \
  --site-domain site-a.example \
  --pending-txn-id <pending-txn-id> \
  --login-probe-url http://127.0.0.1:8080/api/login \
  --format json
```

常见失败对照：

| 失败用例 | 常见根因 |
|---|---|
| `*.no_outbox` / `write-idempotency` | 代写接口误触发了本地发消息的发件箱 Hook |
| `members.local_user_address_resolution` | 未把 `<local_user_id>@<site_domain>` 识别为本站用户而错建影子用户 |
| `redact.mandatory_execution` | 撤回只打了标记却未清空 `content` 和 `fallback_text` |
| `outbox.monotonic_cursor` | 游标未按单调整数排序，或同 `txn_id` 邀请产生了重复发件箱记录 |
| `shadow_users.cannot_login` | 登录或联邦操作入口未拦截 `is_shadow` 用户，或错误码不是 `SHADOW_USER_FORBIDDEN` |

### 第 6 步：上线配置检查清单

- `kizuna.yaml` 仅在内网暴露 `8449`，公网反代仅转发 `/.well-known/kizuna` 与 `/_kizuna/` 到 `8448`，**禁止改写路径、查询串与请求体**（否则破坏 RFC 9421 签名）。
- 共享密钥至少 32 字符，由站点后端与边车通过 Secret 文件或 `KIZUNA_ADAPTER_SECRET` 共享。
- 首次启动前执行 `kizuna keys init`，确认 `GET /.well-known/kizuna` 与 `GET /readyz`、`GET /metrics` 均正常。
