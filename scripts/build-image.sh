#!/usr/bin/env bash
# =============================================================================
# movieclaw Go Docker 镜像构建脚本
#
# 用法：
#   ./scripts/build-image.sh                  # 构建 movieclaw:latest（本机架构）
#   TAG=v0.54.0 ./scripts/build-image.sh      # 指定标签（同时注入版本号）
#   PLATFORM=linux/amd64 ./scripts/build-image.sh   # 交叉构建 NAS 常见的 x86_64
#   CN_MIRROR=1 ./scripts/build-image.sh      # 国内镜像源加速（apt/npm/goproxy）
#   OFFLINE_BASE=1 ./scripts/build-image.sh   # 只用本地基础镜像（--pull=false）
#
# TMDB Key 读取顺序：环境变量 TMDB_API_KEY > 仓库根目录 .env 中的 TMDB_API_KEY。
# Key 只通过 --build-arg 传入，不进入构建上下文（.env 已被 .dockerignore 排除）。
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

TAG="${TAG:-latest}"
IMAGE="movieclaw:${TAG}"

# 读取 TMDB Key（可选：未配置时镜像仍可构建，运行时可在设置里配置）
TMDB_KEY="${TMDB_API_KEY:-}"
if [[ -z "$TMDB_KEY" && -f .env ]]; then
    TMDB_KEY="$(grep -E '^TMDB_API_KEY=' .env | tail -1 | cut -d= -f2- | tr -d '[:space:]"'"'" || true)"
fi
if [[ -z "$TMDB_KEY" ]]; then
    echo "提示：未配置 TMDB_API_KEY，镜像将不带默认 TMDB Key（运行时可配置）" >&2
fi

# 版本号：优先 VERSION；TAG 为 vX.Y.Z 时取去掉 v 的版本；否则取 contracts.Version
if [[ -z "${VERSION:-}" ]]; then
    if [[ "$TAG" =~ ^v[0-9] ]]; then
        VERSION="${TAG#v}"
    else
        VERSION="$(sed -n 's/^const Version = "\(.*\)"/\1/p' server/contracts/contracts.go | head -n 1)"
    fi
fi
if [[ -z "$VERSION" ]]; then
    echo "错误：无法确定 VERSION" >&2
    exit 1
fi

# --shm-size：前端构建的并行 worker 靠 /dev/shm 通信，给足 2G 避免静默死锁。
BUILD_ARGS=(
    --build-arg "TMDB_API_KEY=$TMDB_KEY"
    --build-arg "VERSION=$VERSION"
    # 前端构建的并行 worker 靠 /dev/shm 通信，给足 2G 避免静默死锁。
    --shm-size=2g
)

# 国内网络加速
if [[ "${CN_MIRROR:-0}" == "1" ]]; then
    BUILD_ARGS+=(
        --build-arg "NPM_REGISTRY=https://registry.npmmirror.com"
        --build-arg "GOPROXY=https://goproxy.cn,direct"
        # apt 也要换源：ffmpeg 的依赖链很长，直连 deb.debian.org 经代理时
        # 常在半路 400/超时，整个构建就废在最后一层
        --build-arg "APT_MIRROR=mirrors.tuna.tsinghua.edu.cn"
    )
fi

# 交叉构建（如在 Apple Silicon 上给 x86_64 NAS 出镜像）
if [[ -n "${PLATFORM:-}" ]]; then
    case "$PLATFORM" in
        linux/amd64|linux/arm64) ;;
        *)
            echo "错误：PLATFORM 只支持 linux/amd64 或 linux/arm64，当前为 $PLATFORM" >&2
            exit 1
            ;;
    esac

    # 目标架构不是 Docker 守护进程原生架构时，必须先有 binfmt/QEMU。
    # 提前检测可以避免跑完构建后，才在 seconv 自检层报 exec format error。
    docker_arch="$(docker info --format '{{.Architecture}}' 2>/dev/null || true)"
    case "$docker_arch" in
        x86_64) docker_arch="amd64" ;;
        aarch64) docker_arch="arm64" ;;
    esac
    target_arch="${PLATFORM#linux/}"
    if [[ "$docker_arch" != "$target_arch" ]]; then
        builder_platforms="$(docker buildx inspect --bootstrap 2>/dev/null \
            | sed -n 's/^Platforms:[[:space:]]*//p' \
            | tr ',' '\n' \
            | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')"
        if ! grep -Fxq "$PLATFORM" <<<"$builder_platforms"; then
            echo "错误：当前 Docker builder 不能执行 ${PLATFORM}。" >&2
            echo "请先安装/启用 binfmt(QEMU)，或在对应架构设备上原生构建。" >&2
            exit 1
        fi
    fi
    BUILD_ARGS+=(--platform "$PLATFORM")
fi

# 离线构建：只用本地已有的基础镜像，不去 registry 查元数据。
# 适用于 Docker 守护进程出网不畅的环境（如 fake-ip 代理模式下，dockerd 自身
# 的请求不经宿主代理，会卡在解析出的 198.18.x 地址上）。
# 前提：node/golang/debian 三个基础镜像本地已存在。
if [[ "${OFFLINE_BASE:-0}" == "1" ]]; then
    BUILD_ARGS+=(--pull=false)
fi

echo "构建 ${IMAGE}（VERSION=${VERSION}）……"
docker build "${BUILD_ARGS[@]}" -t "$IMAGE" .

echo "验证 ${IMAGE}（字幕运行时、健康检查/spec_hash、登录、静态前端）……"
EXPECTED_VERSION="$VERSION" ./docker/image-smoke-test.sh "$IMAGE"

echo "完成：${IMAGE}（VERSION=${VERSION}，镜像冒烟已通过）"
