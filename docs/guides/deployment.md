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
location /_kizuna/           { proxy_pass http://kizuna:8448; client_max_body_size 8m; }
```

## 3. 与站点后端接线

| 方向 | 地址 | 说明 |
|---|---|---|
| 边车 → 站点 | `site.adapter_url` | 适配接口，Bearer 共享密钥 |
| 站点 → 边车（可选） | `http://kizuna:8449/local/v1/outbox/push` | 写入发件箱后推送，消除长轮询延迟；边车只用它唤醒拉取，事件一律按游标顺序处理 |
| 站点 → 边车 | `POST http://kizuna:8449/local/v1/rooms/{local_room_id}/federate` | 请求体 `{"actor_local_user_id": "..."}`；边车生成联邦房间 ID 并回调 `PUT /rooms/{room_id}/federation` |

开启联邦以后，站点照常在发件箱里写入本地消息、邀请、加入与离开，边车会把它们转发给持有方或对端。运维也可以在命令行开启联邦：

```bash
kizuna room federate --config /etc/kizuna/config.yaml --room <本地房间 ID> --actor <本地用户 ID>
```

## 4. 与对端建立联邦

双方互相把对方加入 `peers`（域名 + endpoint），并确认能访问对方的 well-known：

```bash
curl -s https://site-b.example/.well-known/kizuna | jq '.server, .capabilities, [.keys[].kid]'
```

`capabilities` 是边车已实现的能力与站点声明能力的交集。

## 运维

| 任务 | 命令或端点 |
|---|---|
| 运行状态、待提交事件、未应用与未投递事件、最近的死信 | `kizuna status`（`GET /local/v1/status`） |
| 存活与就绪探针 | `GET /healthz`、`GET /readyz`（站点不可达时就绪返回 503） |
| 立即生成快照 | `kizuna snapshot`；定时快照保存在 `storage.snapshot.dir` |
| 从站点重建 ID 映射 | `kizuna mappings rebuild`；边车启动时若映射表为空，也会自动重建 |

### 密钥轮换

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
| 持有房间的事件日志 | 只能从快照恢复：停止边车，用最近的快照文件替换 `storage.path`，再启动。映射重建的输出或启动日志中出现 `orphan_owner_rooms` 时说明需要恢复快照 |

### 死信

无法自动处理的事件会写入死信，不会阻塞后续事件，常见原因如下：

- 对端拒绝了本站提交的事件，例如发送者已被移出群聊。
- 站点拒绝了代写请求，例如回声确认找不到对应的待确认消息。
- 本站发件箱里出现了当前版本尚未支持的事件类型。

`kizuna status` 会列出最近的死信及原因。
