# 文档索引

## 术语与架构决策

- [领域术语表](../CONTEXT.md)：全仓库统一中英文术语与禁止混用的同义词
- [ADR-0001：房间归属制与消息流](adr/0001-room-ownership-and-message-flow.md)
- [ADR-0002：RFC 9421 签名、密钥发布与轮换、防重放](adr/0002-http-signatures-and-key-lifecycle.md)
- [ADR-0003：事件信封、序号与补发](adr/0003-event-envelope-sequence-and-backfill.md)
- [ADR-0004：版本与能力协商](adr/0004-versioning-and-capability-negotiation.md)
- [ADR-0005：边车存储与可重建映射](adr/0005-sidecar-storage-and-rebuildable-mappings.md)
- [ADR-0006：明文 HTTP 的例外开关](adr/0006-insecure-http-escape-hatch.md)
- [ADR-0007：v1 成员关系、邀请与历史可见性](adr/0007-membership-invites-and-history-visibility.md)
- [ADR-0008：富消息媒体代理、跨站私聊前置鉴权与治理语义](adr/0008-rich-media-dm-and-governance.md)
- [ADR-0009：流式媒体代理、资料 TTL 刷新与自定义图片表情反应](adr/0009-streaming-media-profile-ttl-and-custom-reactions.md)
- [ADR-0010：机器人成员标识、机器人准入、结构化提及与流式草稿](adr/0010-bots-mentions-and-streaming-drafts.md)
- [ADR-0011：well-known 上限声明、持有方内容上限与入站分组限流](adr/0011-limits-and-rate-limiting.md)
- [ADR-0012：文件与语音媒体条目、接收策略占位、内容哈希与独立媒体域名](adr/0012-file-voice-and-safe-media.md)
- [ADR-0013：置顶快照、转发标记与话题线程](adr/0013-pins-forward-and-threads.md)
- [ADR-0014：对接申请与审批](adr/0014-peering-requests.md)
- [ADR-0015：房间状态快照、准入策略、公开加入、入群申请与房间目录](adr/0015-room-access-knock-and-directory.md)
- [ADR-0016：归属移交、续建房间与墓碑](adr/0016-ownership-transfer-and-continuation.md)
- [ADR-0017：性能基准与单实例高吞吐优化](adr/0017-performance-baseline-and-throughput.md)
- [ADR-0018：机器人命令清单](adr/0018-bot-commands.md)
- [ADR-0019：机器人权限申请](adr/0019-bot-grants.md)

## 协议与契约

- [服务器间协议 v1 参考文档](protocol/v1.md)：发现端点、签名格式、事件信封、业务端点与错误码
- [适配接口 OpenAPI 3.1 规范](../api/adapter/v1/openapi.yaml)：边车与站点后端之间的内网 HTTP 契约
- [面向 AI 的接入单页手册（llms.txt）](../llms.txt)：压缩版契约、7 条硬不变量与一致性测试闭环命令
- [站点接入 Agent Skill](../skills/kizuna-adapter-integration/SKILL.md)：供外部站点仓库的 AI Coding Agent 按步实现适配器并验收

## 运维与协作

- [部署指南](guides/deployment.md)：配置、密钥、反向代理、与站点接线、运维与数据恢复
- [发版手册](guides/release.md)
- [文档责任地图](agents/docs-map.md)
- [任务跟踪指南](agents/issue-tracker.md)
