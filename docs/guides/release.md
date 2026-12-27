# 发版手册

版本号从 `v0.1.0` 起步。release-please 按提交信息计算版本；何时发版由维护者合并 release PR 决定。

## 版本规则

版本号格式为 `MAJOR.MINOR.PATCH`（主版本.次版本.补丁）。`release-please-config.json` 使用 `"versioning": "default"`，并开启 `bump-minor-pre-major` 与 `bump-patch-for-minor-pre-major`，由提交类型决定升哪一位：

| 自上次发版以来最高级别的提交 | 1.0 之前（如 0.1.3） | 1.0 之后（如 1.2.3） |
| --- | --- | --- |
| 只有 `docs` / `ci` / `chore` / `test` / `style` / `build` | 不发版 | 不发版 |
| `fix` / `perf` / `refactor` / `revert` / `deps` | 升补丁位 → 0.1.4 | 升补丁位 → 1.2.4 |
| `feat` | 升补丁位 → 0.1.4 | 升次版本 → 1.3.0 |
| 破坏性变更：标题类型后加 `!`（如 `feat(adapter)!: ...`），或正文写 `BREAKING CHANGE: ...` | 升次版本 → 0.2.0 | 升主版本 → 2.0.0 |

适配接口、服务器间协议、配置格式或 CLI 出现不兼容变化时，必须在对应提交标出破坏性变更，否则站点跟随浮动标签 `x.y` 时会被动升级到不兼容版本。

PR 的 `API compatibility` 检查会用 apidiff 比较 `adapter/v1` 类型包、用 oasdiff 比较 `api/adapter/v1/openapi.yaml`；检测到不兼容变化而 PR 的提交（或 PR 标题）都没有标出破坏性变更时失败。本地可先运行 `make compat`（需 `make install-tools`）。服务器间协议、配置与 CLI 没有自动检测，仍靠人工判断。

### 修正或指定版本

- **漏标破坏性变更**：release PR 合并前，往 `main` 补一笔提交，正文最后一行写正确版本，例如 `Release-As: 0.3.0`。它只对下一次发版生效：
  ```
  git commit --allow-empty -m "chore: 修正下一版本号" -m "Release-As: 0.3.0"
  ```
- **从 0.x 升到 1.0.0**：没有提交类型能表达「进入稳定版」，需要手动指定一次。在 `release-please-config.json` 的 `packages["."]` 里加 `"release-as": "1.0.0"`，经 PR 合入；1.0.0 发布后立即用另一个 PR 删除该项，否则后续每次发版都会被固定为 1.0.0。

## 合并规则

`main` 的规则集要求经 PR 合并、`CI OK` 通过，并开启「分支须与 main 同步」（strict）：

| 规则 | 影响 |
| --- | --- |
| strict | PR 落后于 `main` 时不能合并，先点「Update branch」并等 CI 重跑。release PR 落后时：若 `main` 新增了可发版提交，release-please 会自动重建它（版本号与 CHANGELOG 随之更新）；若只新增了 `docs` / `ci` / `chore` 等提交，release-please 不会更新它，需要手动点「Update branch」，版本内容不受影响 |
| 合并方式 | 功能 PR 默认用普通合并（保留原子提交，每笔各成一条 CHANGELOG），也允许 rebase 与 squash；squash 时 PR 标题即提交信息，破坏性变更的 `!` 要写在 PR 标题上。release PR 用 squash |
| 绕过 | 管理员只能在 PR 中绕过检查（紧急情况），不能直接推送到 `main` |

## 发一个版本

1. 可发版的提交合入 `main` 后，release-please 会创建或更新 `chore(release): 发布 x.y.z` PR，里面是版本号和 CHANGELOG。
2. 想发版时，确认这个 PR 已与 `main` 同步且 `CI OK` 通过，再用「Squash and merge」合并它。没合并之前，新的提交会继续累积进同一个 PR。
3. 合并后，流水线会自动完成以下步骤：
   - 创建 tag 与草稿 Release；
   - 在受 `main` 分支保护的 `release` Environment 中构建 linux/darwin × amd64/arm64 二进制、生成 SBOM，并对 checksums 签名；
   - 推送多架构镜像 `ghcr.io/vod-studio/kizuna:x.y.z`，同时更新浮动标签 `x.y` 与 `latest`，并对镜像 digest 签名；
   - 下载全部 Release 产物严格校验签名与校验和，核对各镜像标签指向同一 digest 后在双架构运行 `version` 与 `conformance --refsite` 冒烟测试，全部通过才把草稿公开。

> **首次发版提示**：GHCR 新创建的容器包 `ghcr.io/vod-studio/kizuna` 默认可见性为私有。首个版本发布后，请在组织 Packages 设置中将其改为 Public 并确认关联本仓库，外部部署才能匿名拉取。

## 发布网页组件

`@violetjs/kizuna` 的版本与边车无关，以 [`packages/kizuna/package.json`](../../packages/kizuna/package.json) 为准，由 [Publish npm package](../../.github/workflows/publish-npm.yml) 手动发布：

1. 改好 `package.json` 的版本，并在 [`CHANGELOG.md`](../../packages/kizuna/CHANGELOG.md) 顶部加上同一版本的说明，随改动合并到 `main`。
2. 运行工作流，填写版本号，保持 `publish` 关闭。默认只做类型检查、测试、打包和离线发布演练，不验证 npm 授权。
3. 首次切换时，确认 GitHub 的 `npm` 环境只允许 `main`，再到该包的 npm Settings → [Trusted publishing](https://docs.npmjs.com/trusted-publishers/) 添加 GitHub Actions：组织 `VOD-Studio`、仓库 `kizuna`、工作流 `publish-npm.yml`、环境 `npm`，允许 `npm publish`。新绑定须在 2 天内首次成功发布，演练不算。
4. 在 `main` 上勾选 `publish` 再运行一次。工作流重新验收，发布作业核对本次演练产物的 SHA-256 后通过 OIDC 发布，不重新构建。

用 `npm view @violetjs/kizuna@<版本号> version dist.integrity` 核对发布结果。已发布的版本不能覆盖；如未发布且鉴权失败，先检查绑定再重试。确认 OIDC 发布成功且旧令牌无人使用后，再撤销旧令牌并移除对应的 GitHub secret。

改动组件源码后运行 `make card`，把构建结果更新到授权页面内嵌的 `internal/app/manage/kizuna-card.js`；两者不一致时 CI 会失败。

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
