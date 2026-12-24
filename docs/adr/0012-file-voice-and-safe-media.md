# ADR-0012：文件与语音媒体条目、接收策略占位、内容哈希与独立媒体域名

- 状态：已采纳
- 日期：2026-12-24
- 关联议题：#19、#27、#28

## 背景

既有 `kizuna.message.media` 主要面向图片与视频流播放，缺少文件附件名、语音时长与波形、接收策略不一致时的降级占位，以及面向任意文件下载时的完整性校验与同源脚本隔离保护。

## 决策

### 1. 扩展 `MediaItem` 与能力标识

在 `kizuna.message.media` 的 `items[]` 中新增以下可选字段，保持与旧版消息完全向后兼容：

- `kind`：`image` / `video` / `audio` / `voice` / `file`。缺省时按 `mime_type` 推断（`image/*` → `image`、`video/*` → `video`、`audio/*` → `audio`，其余 → `file`）。
- `name`：原始文件名（如 `report.pdf`、`clip.ogg`）。
- `duration_ms`：语音、音频或视频时长（毫秒）。
- `waveform`：语音波形振幅采样数组。
- `sha256`：原始媒体字节的 64 位小写十六进制 SHA-256 摘要，由发送方站点在媒体元数据中提供。
- `thumbnail`：可选的缩略图/封面引用（`MediaThumbnail`），携带独立 `media_id`、`mime_type`、可选 `size`/`width`/`height`/`sha256` 及入站签名 `url`。
- `unavailable` / `unavailable_reason`：仅由接收方边车在写入本地站点前按接收策略填充，出站时清除。

新增两个标准能力标识：`core.media.file` 与 `core.media.voice`。若接收站点未声明对应能力，含 `file` 或 `voice` 条目的媒体消息按 `fallback_text` 降级为纯文本消息，不丢失可读提示。

### 2. 接收策略公开与单条拒收占位

- 接收方边车将其 `media.max_file_bytes` 与 `media.allowed_mime` 通过 `/.well-known/kizuna` 的 `limits` 公开（见 [ADR-0011](0011-limits-and-rate-limiting.md)）。
- 入站处理 `kizuna.message.media` 时，边车逐条对照本机策略检查 `size` 与 `mime_type`：
  - 超出策略的条目置为 `unavailable: true` 并填写 `unavailable_reason`（如 `size_exceeded`、`mime_not_allowed`），清除其 `url`，同时**保留** `name`、`size`、`mime_type`、`kind` 等元数据供站点展示占位卡片；
  - 同一消息内的其余合规条目照常签发代理 `url`，整条消息按房间序号正常写入，不因单条超限而丢弃消息或阻断序号。

### 3. 内容哈希校验与按内容哈希去重缓存

- 媒体代理签发的本地访问 URL 将 `sha256`、`kind`、`name` 纳入 HMAC-SHA256 签名覆盖，同时支持由联邦引擎登记媒体元数据供内网 Bearer 访问校验。
- 当媒体带有预期 `sha256` 时，接收方边车在完整流式落盘期间实时计算实际 SHA-256；若两者不符（如源站在消息发出后替换了文件），立即删除临时文件并拒收返回错误，绝不写入缓存或交给客户端。
- 磁盘 LRU 缓存按内容 SHA-256 存储实体 blob 并维护引用计数：不同 `media_id` 若指向相同字节内容，只占用一份磁盘空间与缓存配额。

### 4. 安全下载响应头

所有媒体代理响应（含缓存命中、回源透传、Range 分片、HEAD 与 S2S 端点）统一附带：

- `X-Content-Type-Options: nosniff`
- `Content-Security-Policy: sandbox; default-src 'none'`

仅安全内联白名单内的图片/音视频类型且 `kind != "file"` 时允许内联展示；凡 `kind == "file"` 或非白名单内联类型（包括但不限于 `text/html`、`image/svg+xml`、`application/pdf`、`application/octet-stream` 等）一律附带 `Content-Disposition: attachment`（若带合法 `name` 则按 RFC 6266 编码文件名）。伪装成安全图片/音视频 MIME 却嗅探出 HTML/SVG/JS 的响应仍直接以 `415` 拒绝。

### 5. 独立对外媒体域名

支持通过 `media.public_url` 与可选 `media.listen` 将媒体代理独立暴露在单独的外部域名（如 `https://media.site-a.example`）下，使浏览器在独立源上加载媒体文件，进一步与主站 Cookie 与会话隔离：

- 配置 `media.public_url` 时，边车签发 `/media/{media_id}?exp=...&sig=...` 格式的外部代理链接；
- 配置 `media.listen` 时，边车启动仅挂载媒体路由的独立 HTTP 监听，仅接受 HMAC 签名链接，绝不暴露本地管理、推送或共享密钥鉴权端点。

## 权衡

- 带 `sha256` 的未缓存媒体在首次收到 Range 请求时先完整落盘校验哈希再切片响应：牺牲一次首字节延迟，换取防篡改与全文件完整性保证；验证落盘后后续拖动均直接从本地磁盘缓存零跨网返回 206。
