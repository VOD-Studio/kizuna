# ADR-0011：well-known 上限声明、持有方内容上限与入站分组限流

- 状态：已采纳
- 日期：2026-12-24
- 关联议题：#19、#25、#26

## 背景

在跨站联邦中，不同站点的运维对群名长度、群简介长度、正文大小以及可承受的入站请求速率有各自诉求。若缺乏统一的上限公开机制与分组限流保护：

1. 镜像站点无法提前获知持有方的内容上限与单用户提交频率，只能在盲目提交失败后排障；
2. 单个对端突发补发或媒体拉取会挤占核心投递与提交配额，引发连锁重试雪崩；
3. 限流响应若返回固定的 `Retry-After` 而发送方不遵守，会放大无效重试。

## 决策

### 1. `/.well-known/kizuna` 新增 `limits` 声明

`GET /.well-known/kizuna` 的响应体增加可选的 `limits` 对象，集中公开本服务器作为持有方与接收方的策略上限：

```json
{
  "limits": {
    "max_room_name_bytes": 128,
    "max_room_topic_bytes": 1024,
    "max_message_body_bytes": 16384,
    "max_media_file_bytes": 10485760,
    "allowed_media_mime": ["image/jpeg", "image/png", "image/webp"],
    "user_submit_rate": 500,
    "user_submit_burst": 1000
  }
}
```

- 内容上限（`max_room_name_bytes`、`max_room_topic_bytes`、`max_message_body_bytes`）按 UTF-8 字节长度计量，默认均为 `0`（不设限，与既有行为一致），值为 `0` 时在 `well-known` 中省略。
- `limits` 结构同样承接媒体接收策略（`max_media_file_bytes`、`allowed_media_mime`，见 [ADR-0012](0012-file-voice-and-safe-media.md)）与持有方单用户提交频率（`user_submit_rate`、`user_submit_burst`）。

### 2. 持有方内容上限校验与发送方错误回传

- 持有方在定序前校验本站房间的内容长度：
  - `kizuna.room.update` 的 `name` 不得超过 `max_room_name_bytes`，`topic` 不得超过 `max_room_topic_bytes`；
  - `kizuna.message.text` 的 `body`、`kizuna.message.media` 的 `caption` 以及 `kizuna.message.edit` 对应字段不得超过 `max_message_body_bytes`。
- 超限时持有方拒绝定序，返回 `422 CONTENT_TOO_LARGE`（`retryable: false`）。
- 接收站点对已经持有方定序并投递的事件原样接受，**绝不截断也不拒收**，保证所有参与站点日志一致。
- 发送方边车收到永久性提交拒绝（含 `CONTENT_TOO_LARGE`）后，若事件携带 `txn_id`，通过适配接口 `POST /rooms/{room_id}/messages/reject` 将拒绝错误码与原因带回发送方站点，供站点标定失败状态或提示用户；若旧版站点未实现该端点（返回 `404`/`405`），边车记录日志并转入死信，不阻塞后续队列。

### 3. 入站 S2S 分组令牌桶限流与 `Retry-After`

- 边车在进程内维护按 `(peer_domain, group)` 隔离的令牌桶限流器，端点分为六组：`submit`、`deliver`、`backfill`、`ephemeral`、`media`、`profile`。某一对端在某一组超限时**仅影响该组**，不影响其他分组或其他对端。
- 持久化通道分组超限时返回 `429 RATE_LIMITED`（`retryable: true`），响应头 `Retry-After` 按令牌桶距下一个可用令牌的实际等待秒数向上取整计算（至少 `1` 秒）。
- 瞬态通道分组（`ephemeral`）超限时**静默丢弃并返回 `204 No Content`**，避免瞬态事件引发无意义错误日志或重试。
- 持有方额外按 `(sender_federation_id)` 维护单用户提交频率令牌桶（`user_submit`），超限时返回 `429 RATE_LIMITED` 与精确 `Retry-After`。
- 出站投递、提交、补发与用户事件投递在收到带 `Retry-After` 的可重试错误时，下次重试等待时间取 `max(指数退避, Retry-After)`。
- 所有限流阈值均通过配置文件 `rate_limit` 调整，默认阈值足够宽裕，正常流量下不触发；同时暴露 Prometheus 指标 `kizuna_rate_limited_total{group=...}`。

## 权衡

- 选择进程内令牌桶而非 SQLite 持久化计数：避免高频入站请求对数据库造成写放大，符合单机边车架构；重启后令牌桶重新填满在可接受范围内。
- 内容上限按 UTF-8 字节而非字素簇计算：实现确定、零歧义，且直接对应网络传输与存储开销。
