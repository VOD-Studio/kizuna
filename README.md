# Kizuna

独立部署的站点间聊天联邦边车（Sidecar）。每个站点在后端旁部署一份 Kizuna 进程，让不同技术栈的独立聊天站点以**真实用户身份**（头像、昵称、引用、编辑撤回、已读与治理）互通群聊与跨站私聊，站点只需实现一层薄适配接口。

```text
站点 A 后端 ──适配接口 (内网 Bearer)──▶ Kizuna A ◀══ S2S 协议 (HTTPS + RFC 9421) ══▶ Kizuna B ◀──适配接口 (内网 Bearer)── 站点 B 后端
```

## 职责边界

Kizuna 采用**房间归属制**（每个联邦房间只由一方权威持有，私聊由发起方持有，不做多主复制），将联邦复杂度收敛在边车内：

| 边车负责（只写一次） | 站点后端负责（薄适配接口） |
|---|---|
| Ed25519 密钥与 RFC 9421 签名 / 防重放 / 对端白名单 | 业务事务内写发件箱，暴露 `GET /outbox` 长轮询（可选推送唤醒） |
| 持有方权威定序（无空洞 `seq`）、投递退避与宕机自动补发 | 持久化不可登录的影子用户与镜像房间，按 `federation_id` 幂等去重 |
| 媒体流式代理（防盗链、大小/MIME 校验、磁盘 LRU 缓存、Range 透传、防开放代理） | 提供代写接口（消息、回声确认、编辑撤回、反应、成员变更、状态） |
| 跨站私聊双侧校验、隐私开关门禁（已读/在线不出站）、治理与屏蔽 | 暴露本地用户资料/隐私开关、房间成员与 `GET /media/{media_id}` 查询 |
| 内置 SQLite WAL 存储、定时快照、ID 映射重建与 Prometheus 指标 | 接入房间联邦开关、远端邀请与私聊触发，通过一致性测试套件验收 |

## 功能一览

| 模块 | 能力 |
|---|---|
| 核心与可靠性 | RFC 9421 签名防重放、白名单、持有方定序、退避投递、缺口/宕机补发、可从站点重建的 ID 映射、`VACUUM INTO` 定时快照 |
| 富消息与扩展 | 多图/视频/音频/语音/文件与贴纸（按 SHA-256 校验与去重的磁盘流式媒体代理、缩略图、安全下载头、独立对外媒体域名、接收策略公开与拒收占位、Range 206 与 Bearer/签名双鉴权）、群资料与准入策略全量快照同步、机器人成员标识与房间准入控制、结构化提及与 `@全体` 校验、流式草稿（节流合并与最终消息取代）、转发标记（不含联邦地址）与话题线程、跨站引用与缺失降级、持有方确认的编辑与撤回、纯文本与自定义图片表情反应按序收敛、拍一拍、持有方创建/计票/自动截止的投票、头像与昵称资料推送及 TTL/手动刷新、命名空间扩展与 `fallback_text` 能力降级 |
| 私聊与实时状态 | 发起方持有的跨站私聊（校验共同联邦房间与接收方开关）、已读水位（断线最终一致、关闭开关不出站）、正在输入与在线状态（瞬态通道不补发、关闭开关不出站、不外发离线时间） |
| 治理、隐私与运维 | 归属移交（持有方把定序权交给另一参与站点，历史与序号不变）、持有方失联后的续建房间与墓碑引导、持有方内容上限与 `well-known` 上限声明、入站按对端 × 端点分组令牌桶限流与 `Retry-After`、持有方单用户提交限流、持有方踢人/禁言（含时长）/角色变更/撤销邀请广播、用户与整站屏蔽（解封自动补发）、账号注销匿名化（保留历史消息）、退出联邦只读归档、内网管理接口与运维 CLI、Prometheus `/metrics` |

## 站点接入流程

1. **对接适配接口契约**
   - Go 站点可直接引用零内部依赖的类型包：
     ```bash
     go get github.com/VOD-Studio/kizuna/adapter/v1
     ```
   - 任意语言站点按 [OpenAPI 3.1 契约](api/adapter/v1/openapi.yaml) 实现，可参考内置内存实现 [conformance/refsite](conformance/refsite)。
   - 使用 AI Coding Agent 接入现有站点时，可直接喂给它根目录 [llms.txt](llms.txt)，或安装随仓提供的接入技能 [skills/kizuna-adapter-integration/SKILL.md](skills/kizuna-adapter-integration/SKILL.md)。
2. **用黑盒一致性测试套件验收**
   ```bash
   # 先用内置参考站点确认套件本身正常（38 项用例）
   kizuna conformance --refsite

   # 验收你的站点适配接口，可按 --groups 逐组调试并输出 JSON 报告
   kizuna conformance \
     --target http://127.0.0.1:8080/adapter/v1 \
     --secret "$KIZUNA_ADAPTER_SECRET" \
     --room-id <local-room-id> \
     --local-user-id <local-user-id> \
     --site-domain site-a.example \
     --json-out report.json
   ```
3. **部署边车并与对端建连**
   完整配置、反向代理（`/.well-known/kizuna` 与 `/_kizuna/`）、密钥轮换、数据恢复与监控抓取见[部署指南](docs/guides/deployment.md)。

## 快速运行

发布镜像位于 `ghcr.io/vod-studio/kizuna`（含具体版本号、`MAJOR.MINOR` 与 `latest` 标签），也可从源码构建：

```bash
make build                                           # 输出 bin/kizuna
cp deploy/config.example.yaml /etc/kizuna/config.yaml
kizuna keys init --config /etc/kizuna/config.yaml    # 生成 Ed25519 服务器签名密钥
kizuna serve --config /etc/kizuna/config.yaml        # 启动公网 S2S (8448) 与内网本地接口 (8449)
```

### 常用运维命令

所有控制命令默认通过配置文件中的 `server.local_listen`（内网 `8449`）与共享密钥调用运行中的边车：

```bash
kizuna status                                        # 运行状态、队列深度与最近死信
kizuna room list                                     # 查看联邦房间与各对端投递进度
kizuna room federate --room <id> --actor <user>      # 为本地房间开启联邦
kizuna room unfederate --room <id> --actor <user>    # 退出联邦并归档
kizuna peers list|add|remove                         # 运行时管理白名单对端
kizuna blocks list|add|remove                        # 屏蔽或解封远端用户 / 服务器
kizuna dead-letters list|replay|delete               # 查看、重放或清理死信
kizuna keys prepare|activate|retire|list             # 无停机密钥轮换
kizuna profiles refresh [--user <name@domain>]       # 立即刷新远端影子用户资料与头像链接
kizuna mappings rebuild                              # 从站点重建丢失的 ID 映射表
kizuna snapshot                                      # 立即生成一致性快照
```

内网健康检查与监控端点：`GET /healthz`、`GET /readyz`、`GET /metrics`（Prometheus 文本格式）。

## 本地开发

```bash
make check    # 依次执行 fmt-check、tidy-check、go vet、golangci-lint 与全量 -race 测试
```

## 文档

| 文档 | 内容 |
|---|---|
| [docs/guides/deployment.md](docs/guides/deployment.md) | 从零接入部署、nginx 反代、Prometheus 监控、密钥轮换与容灾恢复 |
| [api/adapter/v1/openapi.yaml](api/adapter/v1/openapi.yaml) | 站点适配接口 v1 完整 OpenAPI 3.1 规范 |
| [docs/protocol/v1.md](docs/protocol/v1.md) | 服务器间协议 v1 端点、事件信封、签名与错误码 |
| [CONTEXT.md](CONTEXT.md) | 全仓库统一领域术语表 |
| [docs/README.md](docs/README.md) | 全部 ADR、发版手册与文档索引 |
| [llms.txt](llms.txt) | 面向 LLM / AI Agent 的高密度站点接入单页手册 |
| [skills/kizuna-adapter-integration/SKILL.md](skills/kizuna-adapter-integration/SKILL.md) | 可直接安装的站点适配器 AI 接入工作流 Skill |
