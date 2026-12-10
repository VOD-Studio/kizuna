# kizuna

站点间聊天联邦边车：各站部署一份，处理签名、投递、补发与 ID 映射，站点只需实现薄适配接口。

## 已就绪能力

- **边车核心与富消息**：RFC 9421 签名防重放、白名单、持有方定序、投递补发与宕机恢复、图片/贴纸签名媒体代理、引用降级、编辑撤回、表情反应、拍一拍、持有方权威计票投票、资料同步与能力协商回退
- **跨站私聊与状态同步**：发起方持有私聊（共同房间与隐私开关双侧校验）、已读水位断线最终一致与隐私开关、正在输入与在线状态瞬态通道（不补发、不外发离线时间）
- **治理、隐私与运维**：踢人/禁言/角色/撤销邀请广播、用户/服务器屏蔽与解封补发、账号注销匿名化、退出联邦只读归档、内网管理接口与运维 CLI、Prometheus `/metrics` 指标；部署见[部署指南](docs/guides/deployment.md)
- **协议规范、契约与一致性套件**：[服务器间协议 v1](docs/protocol/v1.md)、[OpenAPI 3.1](api/adapter/v1/openapi.yaml)、零依赖 Go 类型包 `adapter/v1` 及黑盒验收工具 `kizuna conformance`

## 运行边车

```bash
kizuna keys init --config /etc/kizuna/config.yaml   # 生成服务器签名密钥
kizuna serve --config /etc/kizuna/config.yaml       # 配置示例见 deploy/config.example.yaml
```

镜像发布在 `ghcr.io/vod-studio/kizuna`，标签包括版本号、`MAJOR.MINOR` 与 `latest`。

## 快速运行一致性验收

```bash
# 使用内置内存参考站点执行完整自检
go run ./cmd/kizuna conformance --refsite

# 针对外部站点适配接口运行验收并导出 JSON 报告
go run ./cmd/kizuna conformance \
  --target http://127.0.0.1:8080/adapter/v1 \
  --secret "$KIZUNA_ADAPTER_SECRET" \
  --room-id <local-room-id> \
  --local-user-id <local-user-id> \
  --json-out report.json
```

完整文档入口见 [docs/README.md](docs/README.md)。
