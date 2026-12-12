# ADR-0009：流式媒体代理、资料 TTL 刷新与自定义图片表情反应

- **状态**：已采纳
- **日期**：2026-12-13

## 决策

在坚持房间归属制（ADR-0001）、渐进兼容演进（ADR-0004）与媒体代理安全边界（ADR-0008）的前提下，补充以下协议与边车行为决策，全部向后兼容 v1：

### 1. 自定义图片表情反应（嵌套 `media`）

- `kizuna.ext.reaction.set`（`ReactionSetPayload`）与适配接口 `SetReactionRequest` / `ReactionRecord` 新增可选嵌套对象 `media`（`ReactionMedia`：`media_id`、`url`、`mime_type`、`width`、`height`、`alt`）。
- `emoji` 保持必填且继续作为反应聚合、幂等去重与 `action: "remove"` 的规范键；`remove` 可省略 `media`。
- 出站时边车校验 `media.media_id`（补全为 `<local_id>@<domain>`）并清空原始 `media.url`；入站时经边车媒体代理签名写入 `media.url`。旧版本对端忽略未知的 `media` 字段，自动退化为短码文本展示。

### 2. 影子用户资料 TTL 定时刷新、手动刷新与免过期本地媒体鉴权

- 影子用户资料不再只在首次失败时重试：新增配置 `tuning.profile_refresh_ttl`（默认 `6h`，缺省不超过 `media.url_ttl / 2`），拉取成功与收到 `kizuna.user.profile` 后均排程下一次刷新，既兜底漏推资料事件，又在签名 URL 过期前自动续签；已注销账号（`kizuna.user.deleted`）与非白名单服务器用户停止刷新。
- 新增本地管理接口 `POST /local/v1/profiles/refresh`（Bearer 鉴权，支持单用户或全量立即刷新）及 CLI `kizuna profiles refresh`。
- 本地媒体代理 `GET /local/v1/media/{media_id}` 除现有 `?exp=&sig=` 查询串鉴权外，同时支持 `Authorization: Bearer <shared-secret>`，供同机站点后端同源代理持久拉取而不受 `url_ttl` 过期影响；`UpsertShadowUserRequest` 与 `ShadowUser` 可选补充 `avatar_media_id`。边车仍不透传源站 `avatar_url`。

### 3. 磁盘流式媒体缓存与 HTTP Range 透传

- 边车媒体代理以磁盘 LRU 缓存替代纯内存 `[]byte` 缓存（临时文件流式写入 + 原子重命名 + 容量淘汰 + 并发合并），解除 S2S 媒体拉取的 `16 MiB` 固定响应上限，严格受 `media.max_file_bytes` 与独立 `media.fetch_timeout` 约束。
- 本地代理（`/local/v1/media/{media_id}`）与 S2S 媒体端点（`/_kizuna/v1/media/{media_id}`）均支持 `HEAD` 与 HTTP `Range`（`206 Partial Content`、`416`、`Accept-Ranges: bytes`）。未命中本地缓存的 `Range` 请求先校验 MIME 白名单、总大小上限与首 512 字节内容嗅探后再流式透传，避免整文件读入内存并降低大视频起播与拖动延迟；若上游对端或站点不支持 `Range` 而返回 `200`，自动降级为流式落盘后本地切片响应 `206`。

## 放弃的备选

- **将反应媒体字段平铺在顶层**：容易出现仅填 `alt`/`mime_type` 却缺 `media_id` 的半残状态，且 `url` 字段命名与 `MediaItem`/`StickerContent` 分裂。
- **仅靠调大配置或内存缓存支持大视频**：无法避免多路并发下的 OOM，且不支持进度条拖动所需的 `206 Partial Content`。
- **透传源站 `avatar_url`**：破坏 ADR-0008 防盗链与隐藏源站地址的安全边界。

## 影响

- 所有变更均在 v1 内平滑演进，旧版边车与站点无需同步停机升级。
- 已有 SQLite 数据库升级时通过追加迁移补齐影子用户匿名化标记与头像媒体 ID，并将历史未设置刷新周期的活跃影子用户排入刷新队列。
