# ADR-0002：RFC 9421 签名、密钥发布与轮换、防重放

- **状态**：已采纳
- **日期**：2026-12-10
- **关联议题**：#1、#2

## 决策

所有服务器间协议请求（`/_kizuna/v1/*`）使用 **RFC 9421 HTTP Message Signatures**（`ed25519`）与 **RFC 9530 `Content-Digest`**（`sha-256`）认证来源服务器身份，禁止自定义签名拼接格式。

### 签名覆盖与参数

- 必签组件：`("@method" "@target-uri" "content-digest")`
- 必填参数：`alg="ed25519"`、`keyid="<origin_domain>#<kid>"`、`created=<unix_sec>`、`expires=<unix_sec>`、`nonce="<base64url_16bytes+>"`
- 无请求体时（如 `GET`）同样发送空串摘要：`Content-Digest: sha-256=:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=:`，确保单一验签路径。
- 签名有效期硬上限：`expires - created <= 300` 秒。

### 公钥发现与轮换

每台边车在 `GET /.well-known/kizuna` 发布服务器元数据与公钥集合（`keys[]` 含 `kid`、`alg`、`public_key`、`not_before`、`expires_at`、`status`）。

| 阶段 | 旧密钥状态 | 新密钥状态 | 说明 |
|---|---|---|---|
| 1. 预发布 | `active`（签名+验签） | `verify_only`（仅验签） | 至少持续一个缓存周期（默认 ≥ 1 小时） |
| 2. 切换 | `verify_only` | `active` | 出站改用新密钥签名，旧密钥在重叠期内仍可验签 |
| 3. 退场 | 移除 | `active` | 重叠期满后从 well-known 文档删除旧密钥 |

对端缓存公钥（遵守 `Cache-Control`，上限 1 小时）；遇到未知 `kid` 时按域名限流强制刷新（最小间隔 30 秒）。

### 防重放与白名单

1. **先白名单后验签**：从 `keyid` 提取 `<origin_domain>`，不在本地白名单内立即返回 `403 PEER_NOT_ALLOWED`，不触发外网公钥抓取。
2. **时间窗校验**：拒绝 `|now - created| > 300s` 或 `now > expires` 的请求（`401 SIGNATURE_EXPIRED`）。
3. **Nonce 去重**：在内存中保留 `(origin_domain, nonce)` 到签名的 `expires`；重复出现返回 `401 REPLAY_DETECTED`。
4. **重启边界**：拒绝 `created` 不晚于进程启动时刻（精确到秒）的签名，返回可重试的 `401 SIGNATURE_EXPIRED`，由对端重签（ADR-0017）。

## 放弃的备选

- **自定义规范化签名**：不同语言与反向代理对路径、头大小写和编码的规范化极易漂移。
- **mTLS 客户端证书**：站点间私钥和 CA 签发、吊销与轮换运维成本高。

## 影响

- 签名校验与 `Content-Digest` 强绑定，任何代理修改路径、查询参数或请求体都会使验签失败。
- 去重集合随进程重启清空，靠重启边界规则防止重放重启前的请求；对端时钟落后时，重启后要等差值过去才会重新通过。
