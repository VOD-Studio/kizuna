#!/usr/bin/env bash
# 发版镜像验收：正式发版（release.yml）与 CI 发版演练（ci.yml）共用同一套检查，
# 保证演练覆盖正式发版才有的按 digest 拉取与标签一致性校验。
#
# 用法：verify-release-image.sh <image> <version>
#   <image>    不带标签的镜像名，如 ghcr.io/vod-studio/kizuna 或 localhost:5000/kizuna
#   <version>  不带 v 前缀的版本号；镜像内 `kizuna version` 的输出必须与之完全相等
# 环境变量 COSIGN_IDENTITY_REGEXP 与 COSIGN_OIDC_ISSUER 同时非空时，额外校验镜像签名（演练不签名，留空）。
set -euo pipefail

image=${1:?缺少 image 参数}
version=${2:?缺少 version 参数}

digest_of() {
  docker buildx imagetools inspect "$1" --format '{{json .Manifest.Digest}}' | tr -d '"'
}

digest=$(digest_of "${image}:${version}")
[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::无法解析 ${image}:${version} digest: ${digest}"; exit 1; }

# 浮动标签 MAJOR.MINOR 与 latest 必须指向同一个索引 digest。
for tag in "${version%.*}" latest; do
  got_digest=$(digest_of "${image}:${tag}")
  [ "$got_digest" = "$digest" ] || { echo "::error::${image}:${tag} digest (${got_digest}) 与 ${version} (${digest}) 不一致"; exit 1; }
done

if [ -n "${COSIGN_IDENTITY_REGEXP:-}" ] && [ -n "${COSIGN_OIDC_ISSUER:-}" ]; then
  cosign verify "${image}@${digest}" \
    --certificate-identity-regexp "$COSIGN_IDENTITY_REGEXP" --certificate-oidc-issuer "$COSIGN_OIDC_ISSUER" >/dev/null
  echo "cosign verify ${image}@${digest}: OK"
fi

# 经典 Docker 镜像存储无法用同一个索引 digest 缓存两个平台，按各自的 manifest digest 拉取。
manifests=$(docker buildx imagetools inspect --raw "${image}@${digest}")
for arch in amd64 arm64; do
  platform_digest=$(jq -er --arg arch "$arch" '
    [.manifests[] | select(.platform.os == "linux" and .platform.architecture == $arch) | .digest]
    | if length == 1 then .[0] else error("expected one manifest for linux/\($arch)") end
  ' <<<"$manifests")
  platform_image="${image}@${platform_digest}"
  got=$(docker run --rm --platform "linux/${arch}" "$platform_image" version)
  [ "$got" = "$version" ] || { echo "::error::linux/${arch} 镜像版本为 ${got}，期望 ${version}"; exit 1; }
  docker run --rm --platform "linux/${arch}" "$platform_image" conformance --refsite >/dev/null
  echo "linux/${arch}: ${got}, conformance --refsite PASS"
done
