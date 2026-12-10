# 发版手册

版本号从 `v0.1.0` 起步。release-please 按提交信息计算版本；何时发版由维护者合并 release PR 决定。

## 版本规则

由 `release-please-config.json` 的 `"versioning": "always-bump-patch"` 控制：每次发版只升补丁位，与提交类型无关，过了 1.0 也一样。

| 自上次发版以来的提交 | 下一版本 |
| --- | --- |
| 只有 `docs` / `ci` / `chore` / `test` / `style` / `build` | 不发版 |
| 含 `feat` / `fix` / `perf` / `refactor` / `revert` / `deps`（包括破坏性变更） | 补丁位 +1，如 0.1.3 → 0.1.4 |

想升次版本或主版本时（例如 0.1.9 → 0.2.0），在任一提交正文的最后一行写 `Release-As: 0.2.0`。它只对下一次发版生效，之后自动回到升补丁位：

```
git commit --allow-empty -m "chore: 发布 0.2.0" -m "Release-As: 0.2.0"
```

## 发一个版本

1. 可发版的提交合入 `main` 后，release-please 会创建或更新 `chore(release): 发布 x.y.z` PR，里面是版本号和 CHANGELOG。
2. 想发版时，确认这个 PR 的 `CI OK` 通过后合并它。没合并之前，新的提交会继续累积进同一个 PR。
3. 合并后，流水线会自动完成以下步骤：
   - 创建 tag 与草稿 Release；
   - 在受 `main` 分支保护的 `release` Environment 中构建 linux/darwin × amd64/arm64 二进制、生成 SBOM，并对 checksums 签名；
   - 推送多架构镜像 `ghcr.io/vod-studio/kizuna:x.y.z`，同时更新浮动标签 `x.y` 与 `latest`，并对镜像 digest 签名；
   - 下载全部 Release 产物严格校验签名与校验和，核对各镜像标签指向同一 digest 后在双架构运行 `version` 与 `conformance --refsite` 冒烟测试，全部通过才把草稿公开。

> **首次发版提示**：GHCR 新创建的容器包 `ghcr.io/vod-studio/kizuna` 默认可见性为私有。首个版本发布后，请在组织 Packages 设置中将其改为 Public 并确认关联本仓库，外部部署才能匿名拉取。

## 失败重试

公开之前失败的 Release 会停在草稿状态。修好问题后对同一个 tag 重跑：

```
gh workflow run release.yml -f tag=v0.1.0
```

已公开的版本拒绝重建。产物有问题时，发一个新的补丁版本。

## 校验下载的产物

```
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/VOD-Studio/kizuna/\.github/workflows/release\.yml@refs/heads/main$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt

cosign verify ghcr.io/vod-studio/kizuna:0.1.0 \
  --certificate-identity-regexp '^https://github\.com/VOD-Studio/kizuna/\.github/workflows/release\.yml@refs/heads/main$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

## 本地演练

```
make check      # 格式、tidy、vet、lint、测试
make snapshot   # 用发版配置构建全部平台的二进制，不签名、不推送
```
