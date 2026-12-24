# ADR-0004：版本与能力协商

- **状态**：已采纳
- **日期**：2026-12-10
- **关联议题**：#1、#2

## 决策

采用**路径大版本 + well-known 能力协商 + 命名空间事件类型 + 必填 `fallback_text`** 的渐进演进策略：不兼容的线协议变更才升大版本，增量功能无需升大版本。

### 协议大版本

- 所有服务器间业务端点以 `/_kizuna/v1/...` 为前缀；`/.well-known/kizuna` 独立于版本之外，声明 `protocol_versions`（如 `["v1"]`）。
- 仅在删除必填字段、修改签名覆盖规则或破坏信封顶层结构时引入 `v2`；双方优先选择共有的最高主版本。

### 能力协商

每台边车在 `/.well-known/kizuna` 的 `capabilities` 数组中声明已启用的能力标识（同时依赖本机站点适配接口所声明的能力）：

| 分层 | 能力标识示例 |
|---|---|
| v1 核心 | `core.text`, `core.media`, `core.reply`, `core.edit`, `core.redact`, `core.read`, `core.ephemeral`, `core.dm`, `core.governance` |
| v1 原生扩展 | `ext.reaction`, `ext.sticker`, `ext.pat`, `ext.poll` |
| 自定义扩展 | `x.<reverse-domain>.<feature>` |
| 边车传输 | `core.batch_submit`, `core.transfer_follow`：只取决于边车版本，站点不声明 |

上表是分层示例，完整清单以[协议参考文档](../protocol/v1.md)与适配接口类型包为准。

两台边车交互时对双方 `capabilities` 求交集，并结合本地站点能力过滤；对端未声明的能力不得发送依赖专用语义的控制命令，若发生扩展消息投递，对端按 `fallback_text` 降级。

### 命名空间与回退

- 核心事件：`kizuna.<category>.<action>`（如 `kizuna.message.text`、`kizuna.message.redact`）。
- 原生扩展事件：`kizuna.ext.<feature>.<action>`（如 `kizuna.ext.reaction.set`、`kizuna.ext.poll.create`）。
- 自定义扩展事件：`x.<reverse-domain>.<action>`。
- 接收方遇到不识别的 `type` 或未启用能力对应的用户可见事件时，**必须**用信封内的 `fallback_text` 正常写入并确认投递，不得报错或阻塞后续 `seq`。

## 放弃的备选

- **每次新增消息类型即升级主版本**：迫使不同站点同时发版，丧失联邦松耦合。
- **静默丢弃未知事件**：会导致用户看到上下文断裂或序号缺口误判。

## 影响

- 站点独有功能（如内容卡片、群任务、公告、称号等）无需侵入核心协议，可直接以扩展事件或纯文本配合 `fallback_text` 互通。
- 一致性测试套件通过能力开关分层验收不同阶段与可选能力。
