<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
  <img src="docs/assets/logo-light.svg" alt="Kizuna" width="360">
</picture>

**让独立部署的聊天站点以真实用户身份互通的联邦边车**

[![CI](https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/VOD-Studio/kizuna?sort=semver)](https://github.com/VOD-Studio/kizuna/releases/latest)
[![Go Version](https://img.shields.io/github/go-mod/go-version/VOD-Studio/kizuna)](go.mod)
[![Go Reference](https://pkg.go.dev/badge/github.com/VOD-Studio/kizuna/adapter/v1.svg)](https://pkg.go.dev/github.com/VOD-Studio/kizuna/adapter/v1)
[![Image](https://img.shields.io/badge/ghcr.io-vod--studio%2Fkizuna-2496ED?logo=docker&logoColor=white)](https://github.com/VOD-Studio/kizuna/pkgs/container/kizuna)
[![License](https://img.shields.io/github/license/VOD-Studio/kizuna)](LICENSE)

[快速开始](#快速开始) · [接入站点](#接入站点) · [部署指南](docs/guides/deployment.md) · [协议参考](docs/protocol/v1.md) · [适配接口](api/adapter/v1/openapi.yaml) · [更新日志](CHANGELOG.md)

</div>

---

Kizuna（絆，「羁绊」）是部署在站点后端旁边的单个 Go 进程。不同技术栈的聊天站点各运行一份，就能互通群聊与私聊：对方用户带着自己的头像和昵称出现在本站房间里，引用、编辑、撤回、已读与治理照常生效。

签名、定序、投递、补发、媒体代理和 ID 映射都由边车完成，站点只需实现一层薄适配接口。

## 架构

```mermaid
flowchart LR
  subgraph A["站点 A"]
    SA["站点后端"] <-->|"内网接口"| KA["Kizuna A"]
  end
  subgraph B["站点 B"]
    KB["Kizuna B"] <-->|"内网接口"| SB["站点后端"]
  end
  KA <==>|"服务器间协议 v1<br/>HTTPS + 签名"| KB
```

- **内网接口**：边车调用站点实现的适配接口，站点调用边车的本地接口；同一共享密钥做 Bearer 鉴权，不对公网开放。
- **服务器间协议**：业务请求都带 RFC 9421 Ed25519 签名；除对接申请外，只接受白名单内的对端。
- **房间归属制**：每个联邦房间同一时刻只由一方的边车权威持有，它分配序号、校验权限并向各参与站点投递；其他站点保存镜像房间。私聊由发起方持有。系统不做多主复制，因此各站看到的消息顺序一致。

| 边车负责 | 站点后端负责 |
|---|---|
| Ed25519 密钥、请求签名、防重放与对端白名单 | 在业务事务内写发件箱，提供 `GET /outbox` |
| 房间定序、退避投递、断线补发 | 保存影子用户与镜像房间，按 `federation_id` 幂等去重 |
| 媒体流式代理、校验与缓存 | 提供消息、成员与房间状态的写入接口 |
| 私聊校验、隐私门禁、屏蔽与限流 | 提供本地用户资料、隐私开关与媒体读取 |
| ID 映射、快照、监控指标与运维 CLI | 提供界面入口，并通过一致性测试套件 |

## 功能

**消息**

- 文本、引用、编辑、撤回与结构化提及（含 `@全体`）
- 图片、视频、音频、语音、文件与贴纸，按 SHA-256 校验并经边车代理
- 表情反应、拍一拍、投票、转发标记与话题线程
- 机器人成员、命令提示与流式草稿
- 机器人向对方站长申请权限，按成员的吩咐踢人、禁言、撤回、置顶、改群资料，或使用对方站点开放的功能；申请和确认都在聊天里用卡片完成，另有边车自带的授权页面
- 机器人来源站可按群或按站点主动交还选定的授权，无需请持有方代为收回
- 对端不支持的内容降级为 `fallback_text` 展示

**房间与成员**

- 群资料、准入策略与置顶列表跨站同步
- 邀请、公开加入、入群申请与房间目录
- 踢人、禁言、角色变更与撤销邀请
- 归属移交：持有方下线前把房间交给另一站点，历史与序号不变
- 续建房间：持有方失联后由参与站点接续，原房间归档并指向新房间

**私聊与状态**

- 跨站私聊，要求双方同在一个联邦房间且接收方允许
- 已读水位、正在输入与在线状态；用户关闭开关后不出站

**可靠性与运维**

- 持久化投递队列，对端宕机恢复后自动补齐
- 对接申请与审批、运行时管理白名单、无停机密钥轮换
- 用户与整站屏蔽、按对端与按用户限流
- 定时快照、ID 映射可从站点重建、Prometheus 指标、死信重放

## 快速开始

用内置的参考站点体验一致性测试，不需要任何配置：

```bash
docker run --rm ghcr.io/vod-studio/kizuna:latest conformance --refsite
```

正式运行需要一个已实现适配接口的站点。先准备配置与签名密钥：

```bash
mkdir -p /srv/kizuna/data /srv/kizuna/secrets
openssl rand -hex 32 > /srv/kizuna/secrets/kizuna-adapter    # 站点后端使用同一份
curl -fsSL https://raw.githubusercontent.com/VOD-Studio/kizuna/main/deploy/config.example.yaml \
  -o /srv/kizuna/config.yaml                                 # 按注释修改
chown -R 65532:65532 /srv/kizuna/data                        # 镜像以 nonroot 运行

docker run --rm \
  -v /srv/kizuna/data:/var/lib/kizuna \
  -v /srv/kizuna/config.yaml:/etc/kizuna/config.yaml:ro \
  ghcr.io/vod-studio/kizuna:0.1 keys init
```

再按[部署指南](docs/guides/deployment.md#2-运行边车)启动边车、配置反向代理并与对端建立联邦。

| 端口 | 用途 | 暴露范围 |
|---|---|---|
| `8448` | 服务器间协议 | 经反向代理以 HTTPS 对外 |
| `8449` | 本地接口、运维 CLI、`/healthz`、`/readyz`、`/metrics` | 仅内网 |

各平台二进制与校验方式见 [Releases](https://github.com/VOD-Studio/kizuna/releases) 和[发版手册](docs/guides/release.md#校验下载的产物)。

## 接入站点

1. **实现适配接口。** 以 [OpenAPI 3.1 规范](api/adapter/v1/openapi.yaml)为准，任何语言都可以实现；[conformance/refsite](conformance/refsite) 是可运行的参考实现。Go 站点可直接引用只含类型与常量的包：

   ```bash
   go get github.com/VOD-Studio/kizuna/adapter/v1
   ```

2. **按能力逐步声明。** `core.text` 必选，其余能力实现一项声明一项，未声明的内容由边车降级。能力、事件与字段清单见[协议参考](docs/protocol/v1.md)。

   声明 `ext.card` 的站点用网页组件 [`@violetjs/kizuna`](packages/kizuna) 显示机器人的申请与确认，不需要自己画界面：

   ```bash
   npm i @violetjs/kizuna
   ```

3. **用一致性测试验收。** 套件共 50 项用例，按站点声明的能力运行；`--groups` 可只跑指定分组：

   ```bash
   kizuna conformance \
     --target http://127.0.0.1:8080/adapter/v1 \
     --secret "$KIZUNA_ADAPTER_SECRET" \
     --room-id <local-room-id> \
     --local-user-id <local-user-id> \
     --site-domain site-a.example \
     --json-out report.json
   ```

用 AI 编程助手接入时，把 [llms.txt](llms.txt) 交给它，或安装[接入 Skill](skills/kizuna-adapter-integration/SKILL.md)。

> 协议参考、接入手册与部署指南中的端点、能力和事件由测试与代码比对，出现遗漏时 CI 失败。

## 常用命令

```bash
kizuna status                                        # 运行状态、队列深度与最近死信
kizuna peers list|add|remove|request|requests        # 管理对端白名单与对接申请
kizuna room list                                     # 联邦房间与投递进度
kizuna room federate --room <id> --actor <user>      # 为本地房间开启联邦
kizuna keys prepare|activate|retire|list             # 无停机密钥轮换
```

房间加入、移交、续建、屏蔽、死信与快照等全部命令见[部署指南](docs/guides/deployment.md#5-运维与监控)。

## 文档

| 文档 | 读者与内容 |
|---|---|
| [部署指南](docs/guides/deployment.md) | 站点运维：部署、对接、监控、密钥轮换与恢复 |
| [适配接口 OpenAPI](api/adapter/v1/openapi.yaml) | 站点开发：边车与站点之间的接口契约 |
| [服务器间协议 v1](docs/protocol/v1.md) | 协议实现：端点、事件、签名与错误码 |
| [llms.txt](llms.txt) · [接入 Skill](skills/kizuna-adapter-integration/SKILL.md) | AI 编程助手：单页接入手册与分步流程 |
| [领域术语表](CONTEXT.md) | 所有人：统一术语 |
| [文档索引](docs/README.md) | 架构决策记录、发版手册与其余文档 |

## 参与开发

需要 `go.mod` 指定的 Go 版本。提交前运行：

```bash
make install-tools   # 首次：安装 lint 与兼容性检查工具
make check           # 格式、依赖、vet、lint 与 -race 测试
```

分支、提交与文档约定见 [AGENTS.md](AGENTS.md)。问题与建议请提交到 [Issues](https://github.com/VOD-Studio/kizuna/issues)。

## 许可证

[MIT](LICENSE) © VOD-Studio
