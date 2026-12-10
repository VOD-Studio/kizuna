# kizuna

站点间聊天联邦边车：各站部署一份，处理签名、投递、补发与 ID 映射，站点只需实现薄适配接口。

## 已就绪能力

- **边车核心**：RFC 9421 签名与防重放、对端白名单、持有方定序、投递与补发、宕机恢复、群房间文字消息与真实身份、可从站点重建的 ID 映射；部署见[部署指南](docs/guides/deployment.md)
- **协议规范与架构决策**：[服务器间协议 v1](docs/protocol/v1.md)、[架构决策记录](docs/README.md) 与 [领域术语表](CONTEXT.md)
- **适配接口契约与 Go 类型包**：[OpenAPI 3.1 规范](api/adapter/v1/openapi.yaml) 与零内部依赖类型包 `github.com/VOD-Studio/kizuna/adapter/v1`
- **黑盒一致性测试套件与内存参考站点**：通过 `kizuna conformance` 对任一站点适配接口跑验收，输出人类可读与 JSON 报告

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
