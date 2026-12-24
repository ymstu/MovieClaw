#!/usr/bin/env bash
# =============================================================================
# movieclaw Go 应用内更新的 Release 产物构建（docs/rewrite-go/m6-plan.md M6.3）
#
# 产出（供 GitHub Release assets，也是应用内更新的下载物）：
#   movieclaw-linux-amd64.tar.gz   overlay 产物：movieclaw 可执行文件 + web/ 静态前端
#   movieclaw-linux-arm64.tar.gz   同上，目标架构 arm64
#   manifest.json                  版本、requires_runtime、平台映射、sha256、下载 URL、changelog
#   manifest.json.sig              Ed25519 签名（配置 RELEASE_SIGNING_KEY 时生成）
#
# 用法：
#   VERSION=0.54.0 ./scripts/build-release-artifacts.sh [输出目录]
#   VERSION 缺省取 server/contracts/contracts.go 的 Version；输出目录缺省 dist/release
#
# 前置条件（CI 与本地相同）：
#   - pnpm install --frozen-lockfile 已完成
#   - node（构建静态前端）
#   - go（构建 linux/amd64 与 linux/arm64 服务端二进制）
#   - 签名密钥只经 RELEASE_SIGNING_KEY（PEM 内容）或 RELEASE_SIGNING_KEY_FILE
#     传入，绝不写入产物/镜像/仓库
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

OUT_DIR="${1:-dist/release}"
RUNTIME_VERSION="$(tr -d '[:space:]' < docker/runtime-version)"
CONTRACTS_VERSION="$(sed -n 's/^const Version = "\(.*\)"/\1/p' server/contracts/contracts.go | head -n 1)"
VERSION="${VERSION:-$CONTRACTS_VERSION}"
if [[ -z "$VERSION" ]]; then
    echo "错误：无法确定版本号（VERSION 为空且 contracts.go 中没有 Version 常量）" >&2
    exit 1
fi

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"

echo "==> 构建 movieclaw v${VERSION} 的更新产物（requires_runtime=${RUNTIME_VERSION}）"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

if [[ "${SKIP_EXTENSION_BUILD:-0}" != "1" ]]; then
    echo "==> 构建浏览器扩展"
    pnpm ext:publish
fi

echo "==> 构建静态前端"
node scripts/build-web-static.mjs "$STAGE/web"

echo "==> 构建 Go 服务端二进制（linux/amd64 + linux/arm64）"
for arch in amd64 arm64; do
    mkdir -p "$STAGE/linux-$arch"
    (
        cd server
        CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
            go build -trimpath \
            -ldflags="-s -w -X github.com/movieclaw/movieclaw/server/internal/buildinfo.Version=$VERSION" \
            -o "$STAGE/linux-$arch/movieclaw" ./cmd/movieclaw
    )
    cp -a "$STAGE/web" "$STAGE/linux-$arch/web"
done

echo "==> 打包产物并生成 manifest.json"
BUILD_ARGS=(
    build
    -out "$OUT_DIR"
    -version "$VERSION"
    -runtime "$RUNTIME_VERSION"
    -platform "linux/amd64=$STAGE/linux-amd64"
    -platform "linux/arm64=$STAGE/linux-arm64"
)
if [[ -n "${DOWNLOAD_BASE_URL:-}" ]]; then
    BUILD_ARGS+=(-download-base-url "$DOWNLOAD_BASE_URL")
fi
CHANGELOG_FILE="${CHANGELOG_FILE:-docs/changelog/v$VERSION.md}"
if [[ -f "$CHANGELOG_FILE" ]]; then
    CHANGELOG_ABS="$(cd "$(dirname "$CHANGELOG_FILE")" && pwd)/$(basename "$CHANGELOG_FILE")"
    BUILD_ARGS+=(-changelog-file "$CHANGELOG_ABS")
fi
if [[ -n "${RELEASE_SIGNING_KEY_FILE:-}" ]]; then
    KEY_FILE_ABS="$(cd "$(dirname "$RELEASE_SIGNING_KEY_FILE")" && pwd)/$(basename "$RELEASE_SIGNING_KEY_FILE")"
    BUILD_ARGS+=(-signing-key-file "$KEY_FILE_ABS")
fi
( cd server && go run ./cmd/release-artifacts "${BUILD_ARGS[@]}" )

echo "==> 校验产物（sha256、tar 布局与签名）"
VERIFY_ARGS=(verify -out "$OUT_DIR" -version "$VERSION")
if [[ -n "${RELEASE_SIGNING_KEY:-}" || -n "${RELEASE_SIGNING_KEY_FILE:-}" ]]; then
    VERIFY_ARGS+=(-require-signature)
    if [[ -n "${RELEASE_SIGNING_KEY_FILE:-}" ]]; then
        VERIFY_ARGS+=(-signing-key-file "$KEY_FILE_ABS")
    fi
fi
( cd server && go run ./cmd/release-artifacts "${VERIFY_ARGS[@]}" )

echo "==> 完成，产物在 $OUT_DIR/"
ls -lh "$OUT_DIR"
