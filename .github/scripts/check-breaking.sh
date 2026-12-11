#!/usr/bin/env bash
# 适配接口兼容性门禁：检测适配接口类型包与 OpenAPI 契约相对基线的不兼容变化，
# 发现不兼容却没有标出破坏性变更时失败。release-please 只看提交信息，漏标会让版本少升一级。
#
# 用法：check-breaking.sh <base-ref> [head-ref]
#   <base-ref>  比较基线，PR 中为目标分支的 base SHA；本地可用 origin/main
#   [head-ref]  默认 HEAD；必须是当前检出的提交（Go 类型按工作区代码分析）
# 环境变量 PR_TITLE 非空时一并检查（压缩合并时以 PR 标题作为提交信息）。
# 依赖：apidiff（golang.org/x/exp/cmd/apidiff）、oasdiff、git、go。
set -euo pipefail

base=${1:?缺少 base-ref 参数}
head=${2:-HEAD}

go_pkg=github.com/VOD-Studio/kizuna/adapter/v1
go_dir=adapter/v1
openapi=api/adapter/v1/openapi.yaml

repo=$(git rev-parse --show-toplevel)
cd "$repo"
[ "$(git rev-parse "$head")" = "$(git rev-parse HEAD)" ] || { echo "::error::head-ref 必须是当前检出的提交"; exit 2; }
merge_base=$(git merge-base "$base" "$head")

tmp=$(mktemp -d)
cleanup() {
  git worktree remove --force "$tmp/base" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

# 1. 本次改动是否已标出破坏性变更：标题类型后带 `!`，或正文含 BREAKING CHANGE / BREAKING-CHANGE footer。
marked=false
bang='^[A-Za-z]+(\([^)]*\))?!: '
if [ -n "${PR_TITLE:-}" ] && grep -Eq "$bang" <<<"$PR_TITLE"; then
  marked=true
fi
while IFS= read -r -d '' msg; do
  if grep -Eq "$bang" <<<"${msg%%$'\n'*}" || grep -Eq '^BREAKING[ -]CHANGE: ' <<<"$msg"; then
    marked=true
  fi
done < <(git log --no-merges --format='%B%x00' "${merge_base}..${head}")

breaking=false

# 2. Go 类型包：在基线工作树导出 API，再与当前代码比较，只列不兼容项。
if git cat-file -e "${merge_base}:${go_dir}" 2>/dev/null; then
  git worktree add --detach "$tmp/base" "$merge_base" >/dev/null 2>&1
  (cd "$tmp/base" && apidiff -w "$tmp/base.export" "$go_pkg")
  go_report=$(apidiff -incompatible "$tmp/base.export" "$go_pkg")
  if [ -n "$go_report" ]; then
    breaking=true
    echo "::group::${go_dir} 不兼容变化（apidiff）"
    echo "$go_report"
    echo "::endgroup::"
  fi
fi

# 3. OpenAPI 契约：ERR 级别视为不兼容，WARN 级别只提示。
if git cat-file -e "${merge_base}:${openapi}" 2>/dev/null; then
  git show "${merge_base}:${openapi}" >"$tmp/base.yaml"
  if ! oas_report=$(oasdiff breaking "$tmp/base.yaml" "$openapi" --fail-on ERR); then
    breaking=true
  fi
  if [ -n "$oas_report" ] && [ "$oas_report" != "No changes detected" ]; then
    echo "::group::${openapi} 契约变化（oasdiff breaking）"
    echo "$oas_report"
    echo "::endgroup::"
  fi
fi

if [ "$breaking" = true ] && [ "$marked" = false ]; then
  echo "::error::检测到适配接口不兼容变化，但提交信息未标出破坏性变更。请在对应提交标题类型后加 \`!\`（如 \`feat(adapter)!: ...\`），或在正文写 \`BREAKING CHANGE: <说明>\`；若确认兼容，请调整改动。"
  exit 1
fi
if [ "$breaking" = true ]; then
  echo "检测到不兼容变化，且已标出破坏性变更。"
elif [ "$marked" = true ]; then
  echo "已标出破坏性变更；适配接口未检测到不兼容变化（协议、配置或 CLI 的变化需人工确认）。"
else
  echo "适配接口未检测到不兼容变化。"
fi
