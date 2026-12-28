# 部署指南

本文面向站点运维与站点实现者：把 Kizuna 边车部署到站点后端旁边，并与对端完成联邦。协议细节见[服务器间协议 v1](../protocol/v1.md)，站点需要实现的接口见[适配接口 OpenAPI](../../api/adapter/v1/openapi.yaml)。

## 前提

- 站点已实现适配接口，并通过一致性测试：

  ```bash
  kizuna conformance --target http://site-backend:8080/adapter/v1 \
    --secret "$KIZUNA_ADAPTER_SECRET" --room-id <本地房间> --local-user-id <本地用户> \
    --site-domain site-a.example
  ```

- 本服务器有一个固定域名，并经 HTTPS 对外提供 `/.well-known/kizuna` 与 `/_kizuna/v1/`。对端暂时没有证书时，可以只对该对端放行明文 HTTP（[ADR-0006](../adr/0006-insecure-http-escape-hatch.md)）。
- 本地用户 ID 只含 `[A-Za-z0-9._-]`，且不超过 64 个字符，它会成为联邦地址 `<local_user_id>@<domain>` 的一部分（[ADR-0007](../adr/0007-membership-invites-and-history-visibility.md)）。

## 1. 准备配置、密钥与共享密钥

```bash
mkdir -p /srv/kizuna/data /srv/kizuna/secrets
openssl rand -hex 32 > /srv/kizuna/secrets/kizuna-adapter   # 站点后端使用同一份
cp deploy/config.example.yaml /srv/kizuna/config.yaml        # 按注释修改
chown -R 65532:65532 /srv/kizuna/data                        # 镜像以 nonroot 运行

docker run --rm -v /srv/kizuna/data:/var/lib/kizuna -v /srv/kizuna/config.yaml:/etc/kizuna/config.yaml:ro \
  ghcr.io/vod-studio/kizuna:0.1 keys init
```

配置项的含义写在 [deploy/config.example.yaml](../../deploy/config.example.yaml) 的注释里，该文件由测试保证始终可解析。

## 2. 运行边车

```yaml
# docker-compose.yml 片段
services:
  kizuna:
    image: ghcr.io/vod-studio/kizuna:0.1   # 跟随 0.1.x 补丁版本
    restart: unless-stopped
    volumes:
      - /srv/kizuna/data:/var/lib/kizuna
      - /srv/kizuna/config.yaml:/etc/kizuna/config.yaml:ro
      - /srv/kizuna/secrets/kizuna-adapter:/run/secrets/kizuna-adapter:ro
    networks: [backend]          # 与站点后端同一私有网络，8449 不映射到宿主机公网端口
    healthcheck:
      test: ["CMD", "/usr/local/bin/kizuna", "status", "--config", "/etc/kizuna/config.yaml"]
      interval: 30s
```

反向代理把对外 HTTPS 的 `/.well-known/kizuna` 与 `/_kizuna/` 转发到 `kizuna:8448`，**不得改写路径、查询串和请求体**，否则签名校验失败。以 nginx 为例：

```nginx
location /.well-known/kizuna { proxy_pass http://kizuna:8448; }
location /_kizuna/v1/media/  { proxy_pass http://kizuna:8448; proxy_buffering off; }
location /_kizuna/           { proxy_pass http://kizuna:8448; client_max_body_size 8m; }
```

## 3. 与站点后端接线

| 方向 | 地址 | 说明 |
|---|---|---|
| 边车 → 站点 | `site.adapter_url` | 适配接口（含 `GET /media/{media_id}` 本地媒体拉取），Bearer 共享密钥 |
| 站点 → 边车（可选） | `POST http://kizuna:8449/local/v1/outbox/push` | 写入发件箱后推送，消除长轮询延迟；边车按游标顺序处理并按 `event_id` 去重 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/{local_room_id}/federate` | 为本地群开启联邦，请求体 `{"actor_local_user_id": "..."}` |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/{local_room_id}/unfederate` | 退出房间联邦，镜像房间转为只读归档并停止投递 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/join` | 本站用户直接加入对端 `join_rule: public` 的群房间，请求体 `{"actor_local_user_id": "...", "federation_room_id": "...", "owner_domain": "可选"}`；返回 `federation_room_id`、`owner_domain`、`local_room_id`（站点暂不可用时省略）与 `join_seq`。成员由边车写回站点，站点不要自行写发件箱；已是成员时幂等成功 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/knock` | 本站用户向对端 `join_rule: knock` 的群房间提交入群申请，请求体同上另加可选 `reason`；返回 `knock_id`、`status`、`created_at`、`expires_at` 等。获批后自动出现镜像房间与成员，被拒绝或过期经适配接口 `POST /knock-results` 通知；待审时长由持有方的 `tuning.knock_ttl` 决定 |
| 站点 → 边车 | `GET http://kizuna:8449/local/v1/directory?peer=<域名>&after=<联邦房间 ID>&limit=<n>` | 查询指定对端列入目录的群房间（默认 100 条，上限 500），返回 `{"items": [{"federation_room_id", "owner_domain", "name", "topic"?, "avatar_url"?, "member_count", "join_rule", "bot_admission"}], "has_more"}`；对端未提供目录返回 `409 CAPABILITY_UNSUPPORTED`，不是已对接的对端返回 `403 PEER_NOT_ALLOWED` |
| 站点 → 边车 | `GET http://kizuna:8449/local/v1/rooms/{local_room_id}/members/{federation_id}/commands` | 查询房间里远端机器人接受的命令，返回 `{"items": [{"name", "aliases"?, "description"?, "source"?, "requires_mention"?}]}`；对端未提供返回 `409 CAPABILITY_UNSUPPORTED`，成员不在房间返回 `404 USER_NOT_FOUND` |
| 站点 → 边车 | `GET`、`PUT`、`DELETE http://kizuna:8449/local/v1/bots/{local_user_id}/peer-grants` | 替本站机器人向对端站长查询、申请或撤回权限；给出 `local_room_id` 时申请以卡片发到该镜像房间，否则用 `peer` |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/bots/{local_user_id}/peer-grants/release` | 为本站机器人交还请求体 `functions` 列出的授权；用 `local_room_id` 指定单群直接授权，或用 `peer` 指定全站授权（二选一）。返回更新后的权限状态；`can_release: false` 表示对端不支持交还 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/{local_room_id}/bot-calls` | 本站机器人在对端房间执行获准的功能；需要确认的返回 `pending`，结果随卡片消息的更新到达 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/cards/{card_id}/withdraw`、`/local/v1/cards/{card_id}/revoke` | 发起人撤回申请、答复者收回授权 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/{local_room_id}/transfer`、`.../continue`、`.../tombstone` | 归属移交、续建与归档，请求体与返回见下文「移交房间归属」与「续建持有方失联的房间」；站点也可以改为写发件箱事件 `kizuna.room.transfer`、`kizuna.room.continue`、`kizuna.room.tombstone` |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/direct-messages` | 发起跨站私聊（校验共同联邦房间与接收方 `allow_federated_dm` 开关） |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/ephemeral` | 低延迟推送正在输入/在线状态/流式草稿（瞬态通道，不重试不补发；草稿受 `tuning.draft_max_fps` 节流与 `tuning.draft_max_bytes` 上限约束） |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/profiles/refresh` | 手动立即重拉指定（`{"federation_id": "..."}`）或全部未匿名影子用户资料与头像链接 |
| 客户端/站点 → 边车 | `GET`/`HEAD http://kizuna:8449/local/v1/media/{media_id}` | 流式媒体代理（支持 `Range` 206、按 SHA-256 去重的磁盘 LRU 缓存与安全下载头）；支持 `?exp=...&sig=...` 或站点后端同源代理直带 `Authorization: Bearer <secret>`（永不过期）；配置 `media.public_url` 与 `media.listen` 后可经独立对外媒体域名 `/media/{media_id}` 提供纯签名访问 |

开启联邦以后，站点在发件箱写入消息（文字、图片、贴纸、引用、编辑、撤回、反应、拍一拍、投票）、已读水位、资料变更、账号注销、治理与退出联邦事件，边车自动完成签名、定序、投递与补发。

```bash
kizuna room federate --config /etc/kizuna/config.yaml --room <本地房间 ID> --actor <本地用户 ID>
```

## 4. 与对端建立联邦

双方互相把对方加入 `peers`（配置文件或运行期 `kizuna peers add`），并确认能访问对方的 well-known：

```bash
curl -s https://site-b.example/.well-known/kizuna | jq '.server, .capabilities, [.keys[].kid]'
```

`capabilities` 是边车已实现的能力与站点声明能力的交集；对端不支持某项扩展能力时自动按 `fallback_text` 降级显示。

### 通过对接申请建立联邦

不想线下交换端点时，可由一方提交申请、另一方审批（[ADR-0014](../adr/0014-peering-requests.md)）。

接收方在配置中开启端点并重启边车：

```yaml
peering:
  accept_requests: true
```

申请方提交申请，这一步会同时把对方加入自己的白名单（申请失败则撤销）：

```bash
kizuna peers request --config /etc/kizuna/config.yaml --domain site-a.example --message "希望联通技术交流群"
```

接收方查看并处理：

```bash
kizuna peers requests --config /etc/kizuna/config.yaml
```

```bash
kizuna peers approve --config /etc/kizuna/config.yaml --domain site-b.example
```

- 批准立即生效且重启后保留，双方即可建立联邦房间。申请方再次执行 `peers request` 得到 `accepted` 即说明已获批准。
- 拒绝用 `kizuna peers reject`；该域名之后的申请直接返回 `403`，需要时仍可 `approve`。整台服务器屏蔽用 `kizuna blocks add --kind server`。
- 批准前核对列表中的 `domain` 与 `endpoint`：域名所有权已验证，但 `message` 是对方自填内容。
- 申请方的 `https://<联邦域名>/.well-known/kizuna` 必须能从公网直接访问且不经重定向，边车不在该主机时由反向代理转发此路径。接收方的边车需要能直连公网 443 端口，此抓取不走 HTTP 代理。
- 待审数量见 `kizuna status` 的 `pending_peer_requests`；30 天无人处理的申请自动清除。

## 5. 运维与监控

| 任务 | CLI / 内网接口（8449，Bearer 鉴权） |
|---|---|
| 运行状态与死信概览 | `kizuna status`（`GET /local/v1/status`） |
| 存活与就绪探针 | `GET /healthz`、`GET /readyz`（站点不可达时返回 503） |
| Prometheus 监控指标 | `GET /metrics`（无需鉴权，仅内网监听） |
| 联邦房间状态与退出联邦 | `kizuna room list` / `kizuna room unfederate`（`GET /local/v1/rooms`） |
| 代本站用户加入对端公开房间 | `kizuna room join --room <联邦房间 ID> --actor <本地用户 ID>`（`POST /local/v1/rooms/join`） |
| 代本站用户提交入群申请 | `kizuna room knock --room <联邦房间 ID> --actor <本地用户 ID> [--reason <理由>]`（`POST /local/v1/rooms/knock`） |
| 查询对端的房间目录 | `kizuna room directory --domain <对端域名>`（`GET /local/v1/directory`） |
| 移交房间归属 | `kizuna room transfer --room <本地房间 ID> --actor <本地用户 ID> --target <接任者联邦地址>`（`POST /local/v1/rooms/{local_room_id}/transfer`） |
| 查看或取消归属移交 | `kizuna room transfers`（`GET /local/v1/transfers`）、`kizuna room transfer-cancel --room <本地房间 ID>`（`DELETE /local/v1/rooms/{local_room_id}/transfer`） |
| 续建持有方失联的房间 | `kizuna room continue --room <本地房间 ID> --actor <本地用户 ID>`（`POST /local/v1/rooms/{local_room_id}/continue`） |
| 归档房间并指向续建房间 | `kizuna room tombstone --room <本地房间 ID> --actor <本地用户 ID> --successor <续建房间 ID> [--domain <持有方域名>] [--reason <说明>]`（`POST /local/v1/rooms/{local_room_id}/tombstone`） |
| 白名单对端动态管理 | `kizuna peers list\|add\|remove`（`GET`、`POST /local/v1/peers`，`DELETE /local/v1/peers/{domain}`） |
| 向对端提交对接申请 | `kizuna peers request --domain <对端域名> [--endpoint <origin>] [--message <留言>]`（`POST /local/v1/peers/request`） |
| 查看与处理收到的对接申请 | `kizuna peers requests`、`kizuna peers approve\|reject --domain <申请方域名>`（`GET /local/v1/peers/requests`、`POST /local/v1/peers/requests/{domain}/approve`、`POST /local/v1/peers/requests/{domain}/reject`） |
| 别的网站的机器人在本站的权限 | `kizuna grants list\|approve\|reject\|set`（`GET`、`PUT /local/v1/bot-grants`，`POST /local/v1/bot-grants/decide`、`/local/v1/bot-calls/decide`） |
| 打开授权页面 | `kizuna grants link`（`POST /local/v1/bot-grants/link`） |
| 用户/服务器屏蔽与解封 | `kizuna blocks list\|add\|remove`（`GET`、`POST /local/v1/blocks`，`DELETE /local/v1/blocks/{kind}/{target}`；解封服务器自动补发） |
| 死信查看、重放与清理 | `kizuna dead-letters list\|replay\|delete`（`GET /local/v1/dead-letters`、`POST /local/v1/dead-letters/{id}/replay`、`DELETE /local/v1/dead-letters/{id}`） |
| 立即刷新影子用户资料 | `kizuna profiles refresh [--user <name@domain>]`（`POST /local/v1/profiles/refresh`） |
| 立即生成快照 / 重建映射 | `kizuna snapshot`（`POST /local/v1/snapshot`） / `kizuna mappings rebuild`（`POST /local/v1/mappings/rebuild`） |

### 允许别的网站的机器人帮忙管理

**升级前先改适配器**：同时声明 `ext.card` 和 `ext.bot.functions`。例如 `GET /bot-functions` 返回 `{"builtins":["member.mute"],"approval":["member.mute"],"delegation":["member.mute"],"items":[]}`，就只开放禁言。旧站点没列出 `builtins` 的标准功能不再开放。更新策略会改变功能版本，原授权须重申；升级前未完成的旧确认不能续用。

普通成员可以发起申请。用 `POST /local/v1/rooms/{local_room_id}/bot-calls` 时带上清单中的 `revision` 和 `request_approval: true`。没有群管资格时，默认由持有方按 `approval` 逐次审批，再由发话人确认。只有在信任机器人来源站核验站长身份时，才在授权卡上额外打开指定功能的委托开关。来源站此时可传入发话人的 `operator_local_user_id`，边车复查站长资格、原消息与授权，仍须发话人确认。站点业务不接受委托。

申请以卡片出现在聊天室里，可以只同意其中几项，并选择 7 天（默认）、30 天或一直有效。只管这一个房间的群管理功能由群主或站长同意，其余只有站长能同意。以后新增的功能不包含在已有的同意里。

查看、调整和收回，以及站点还不能显示卡片时的答复，在边车自带的页面里完成：

```bash
kizuna grants link
```

打开输出的地址就能登录。链接 15 分钟内有效、只能用一次，请勿转发；登录后该浏览器 30 天内有效，更换 `site.secret_file` 会让全部登录失效。站点后台也可以调用 `POST /local/v1/bot-grants/link`，为站长提供一个直达按钮。

不方便用浏览器时用命令处理，例如 30 天内只允许撤回和置顶、再全部收回：

```bash
kizuna grants set --bot helper@site-b.example --functions message.redact,room.pins --duration 30d
```

```bash
kizuna grants set --bot helper@site-b.example
```

### 移交房间归属

持有方打算下线或更换主导站点时，把房间移交给另一个参与服务器（[ADR-0016](../adr/0016-ownership-transfer-and-continuation.md)）。房间 ID、序号与历史保持不变，移交期间照常收发消息。

1. **确认前提**：两端站点都声明 `core.room.transfer`，全部参与服务器运行支持 `core.transfer_follow` 的边车，且接任服务器与其余参与服务器互在白名单内。私聊房间不能移交。
2. **发起**：由持有方的群主或管理员指定接任者，接任者须为接任服务器上的活跃成员，切换后成为群主。
   ```bash
   kizuna room transfer --room <本地房间 ID> --actor <本地用户 ID> --target <用户@接任域名>
   ```
3. **等待切换**：`kizuna room transfers` 的 `state` 依次为 `preparing`（接任方补齐历史并检查互通，进度见 `detail`）与 `committed`（已切换）。`failed` 表示已终止，原因见 `code` 与 `detail`，排除后重新发起；切换前可用 `transfer-cancel` 取消。
4. **保持旧持有方在线**，直到 `pending_servers` 为空：切换前的事件仍由它投递。

站点经本地接口发起时，请求体为 `{"actor_local_user_id", "target_federation_id"}`，返回 `202` 与 `{"federation_room_id", "local_room_id", "direction", "peer", "target_federation_id", "state", "detail"?, …}`；取消返回 `204`，已切换时返回 `409 ROOM_MOVED`。

切换不可撤销；需要换回时由新持有方再移交一次。切换时尚未审批的入群申请按过期处理，申请人需向新持有方重新提交。

### 续建持有方失联的房间

持有方长期离线且确认不会恢复时，任一参与站点都可以续建房间（[ADR-0016](../adr/0016-ownership-transfer-and-continuation.md)）。持有方仍在线时请改用归属移交。

1. **发起续建**：操作者须为原房间的活跃成员，成为新房间的群主。
   ```bash
   kizuna room continue --room <本地房间 ID> --actor <本地用户 ID>
   ```
   边车确认持有方不可达后建立新房间、邀请原成员并归档原镜像，返回新房间的 `federation_room_id`；`skipped` 列出未能邀请的成员，例如其服务器不在本站白名单。中途失败时重复执行同一命令即可接着完成。
2. **原持有方恢复后**：`kizuna room list` 中该房间的 `successor_federation_room_id` 是参与服务器报告的续建房间。群主或管理员核实后归档原房间，其余参与站点随之引导成员前往：
   ```bash
   kizuna room tombstone --room <本地房间 ID> --actor <本地用户 ID> --successor <续建房间的联邦房间 ID>
   ```

经本地接口调用时，`continue` 的请求体为 `{"actor_local_user_id"}`，返回 `200` 与 `{"local_room_id", "federation_room_id", "predecessor_federation_room_id", "skipped"?}`，持有方仍可达时返回 `409 PERMISSION_DENIED`；`tombstone` 的请求体为 `{"actor_local_user_id", "successor_federation_room_id", "successor_owner_domain"?, "reason"?}`，返回 `204`。

续建不可撤销，不复制历史消息，也不继承原房间的角色与禁言。多个站点应先商定由谁续建：已收到续建房间邀请的站点会拒绝再次续建，但彼此尚未互通时仍可能建立出两个房间。

### Prometheus 指标

在同机内网 Prometheus 配置抓取 `kizuna:8449/metrics`：

```yaml
scrape_configs:
  - job_name: kizuna
    static_configs:
      - targets: ["kizuna:8449"]
```

核心指标：
- 队列深度：`kizuna_submit_queue_depth`、`kizuna_undelivered_events`、`kizuna_unapplied_events`、`kizuna_dead_letters_total`
- 投递延迟与失败率：`kizuna_delivery_duration_seconds`（Histogram）、`kizuna_deliveries_total{result="success|error"}`、`kizuna_submits_total{result="success|error"}`
- 治理、限流与媒体代理：`kizuna_blocked_events_total{kind="user|server"}`、`kizuna_rate_limited_total{group="submit|deliver|backfill|ephemeral|media|profile|user_submit|peering"}`、`kizuna_media_proxy_requests_total{result="hit|miss|rejected|error"}`

### 内容上限、限流与独立媒体域名配置

- `limits`（`max_room_name_bytes`、`max_room_topic_bytes`、`max_message_body_bytes`）：默认 `0`（不设限），配置后在 `/.well-known/kizuna` 的 `limits` 中公开，持有方定序时拒绝超限提交（`422 CONTENT_TOO_LARGE`），发送方边车经 `POST /rooms/{room_id}/messages/reject` 将错误带回站点。
- `rate_limit`：按对端 × 端点分组（`submit`、`deliver`、`backfill`、`ephemeral`、`media`、`profile`）与持有方单用户（`user_submit`）执行进程内令牌桶限流；持久化通道超限返回 `429 RATE_LIMITED` 与精确 `Retry-After`，瞬态通道静默丢弃返回 `204`。
- 独立媒体域名：设置 `media.public_url`（如 `https://media.site-a.example`）与可选 `media.listen`（如 `0.0.0.0:8450`）后，独立监听仅服务签名媒体下载（附带 `nosniff`、沙箱 CSP 及附件下载头），与主站 Cookie 与管理端口完全隔离。

### 放行语音、视频与文件

`media.allowed_mime` 默认只含图片。要收发语音，在配置中追加站点实际产生的类型（完整示例见 [deploy/config.example.yaml](../../deploy/config.example.yaml)）：

```yaml
media:
  allowed_mime: [image/jpeg, image/png, image/gif, image/webp, image/avif, audio/mpeg, audio/mp4, audio/ogg, audio/webm, audio/wav]
```

- 发送方与接收方边车都会校验。任一侧未放行，媒体拉取就返回 `415`，因此双方都要更新配置并重启。
- 站点还须在适配接口 `/capabilities` 中声明 `core.media.voice`（`kind: voice`）与 `core.media.file`（`kind: file`），否则对应消息按 `fallback_text` 降级为纯文本。

用 `/.well-known/kizuna` 核对双方**运行中**的边车，而不是磁盘上的配置文件：

```bash
for d in site-a.example site-b.example; do
  curl -s "https://$d/.well-known/kizuna" | jq '{server, capabilities, media: .limits.allowed_media_mime}'
done
```

### 修改配置后生效

边车只在启动时读取 `config.yaml`，不支持热加载；修改后必须重启：

```bash
docker compose restart kizuna
```

- 镜像与 compose 定义都没变时，`docker compose up -d` 不会重启或重建容器，新配置不会生效。
- 单文件挂载在容器启动时绑定。部署脚本若用「写临时文件再改名」的方式替换配置，运行中的容器看到的仍是旧文件，重启后才会挂上新文件；因此核对磁盘文件不能证明配置已生效。
- 部署脚本应在配置内容变化时自动重启边车，例如把配置文件的 SHA-256 写进容器标签，让 `docker compose up -d` 识别变化并重建；升级时把新增配置项合并进既有配置，不要只在首次安装时生成。

### 密钥轮换

支持 CLI 或内网管理接口（`GET /local/v1/keys`、`POST /local/v1/keys/prepare`、`POST /local/v1/keys/{kid}/activate`、`POST /local/v1/keys/{kid}/retire`，调用后立即生效无需重启）：

```bash
kizuna keys prepare           # 1. 预发布：新增 verify_only 密钥，至少等待 1 小时（对端缓存上限）
kizuna keys activate <新 kid> # 2. 切换：新密钥开始签名，旧密钥降为 verify_only
kizuna keys retire <旧 kid>   # 3. 退场：重叠期（至少 1 小时）后删除旧密钥
```

运行中的边车每 30 秒检查一次密钥文件，轮换不需要重启。

### 数据恢复

| 丢失的数据 | 恢复方式 |
|---|---|
| 仅映射表 | 自动或执行 `kizuna mappings rebuild`，依据站点持久化的 `federation_id` 重建 |
| 镜像房间状态 | 重建映射时从站点消息恢复，然后向持有方补发 |
| 持有房间的事件日志 | 停止边车，用最近的快照文件替换 `storage.path`，再启动。映射重建输出 `orphan_owner_rooms` 时说明需要恢复快照 |

### 死信查看与重放

无法自动处理的事件会写入死信，不会阻塞后续事件。排查恢复后可按 ID 重放或清理：

```bash
kizuna dead-letters list --config /etc/kizuna/config.yaml
kizuna dead-letters replay --config /etc/kizuna/config.yaml --id <死信 ID>
kizuna dead-letters delete --config /etc/kizuna/config.yaml --id <死信 ID>
```
