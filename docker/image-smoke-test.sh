#!/usr/bin/env bash
# =============================================================================
# movieclaw Go 镜像冒烟（M6.3）：字幕运行时、健康检查/spec_hash、登录、静态前端
#
# 用法：docker/image-smoke-test.sh <image>
# 环境变量：
#   EXPECTED_SPEC_HASH  期望的 spec_hash（默认冻结值 dc322d18334ee750）
#   EXPECTED_VERSION    可选：期望的健康接口 version
# =============================================================================
set -euo pipefail

IMAGE="${1:-}"
if [[ -z "$IMAGE" ]]; then
    echo "用法：$0 <image>" >&2
    exit 2
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXPECTED_SPEC_HASH="${EXPECTED_SPEC_HASH:-dc322d18334ee750}"
EXPECTED_RUNTIME="$(tr -d '[:space:]' < "$SCRIPT_DIR/runtime-version" 2>/dev/null || true)"

CONTAINER="movieclaw-smoke-$$"
cleanup() {
    docker rm -fv "$CONTAINER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
    echo "镜像冒烟失败：$*" >&2
    if docker inspect "$CONTAINER" >/dev/null 2>&1; then
        echo "--- 容器日志 ---" >&2
        docker logs "$CONTAINER" >&2 || true
    fi
    exit 1
}

echo "==> [1/5] 字幕运行时自检（PGS → SRT）"
docker run --rm --entrypoint /usr/local/bin/movieclaw-subtitle-smoke-test "$IMAGE"

echo "==> [2/5] 检查运行镜像不含 Python / Node 与旧运行时"
if docker run --rm --entrypoint sh "$IMAGE" -c 'command -v python3 >/dev/null 2>&1 || command -v node >/dev/null 2>&1'; then
    fail "运行镜像仍包含 Python 或 Node"
fi
if [[ -n "$EXPECTED_RUNTIME" ]]; then
    ACTUAL_RUNTIME="$(docker run --rm --entrypoint cat "$IMAGE" /etc/movieclaw-runtime | tr -d '[:space:]')"
    if [[ "$ACTUAL_RUNTIME" != "$EXPECTED_RUNTIME" ]]; then
        fail "/etc/movieclaw-runtime=${ACTUAL_RUNTIME}，期望 ${EXPECTED_RUNTIME}"
    fi
fi

echo "==> [3/5] 启动容器并等待健康检查"
docker run -d --name "$CONTAINER" "$IMAGE" >/dev/null
HEALTH_BODY=""
for _ in $(seq 1 90); do
    if ! docker inspect -f '{{.State.Running}}' "$CONTAINER" | grep -qx true; then
        fail "容器在就绪前退出"
    fi
    if HEALTH_BODY="$(docker exec "$CONTAINER" curl -fsS -m 2 http://127.0.0.1:3000/api/v1/health 2>/dev/null)"; then
        break
    fi
    HEALTH_BODY=""
    sleep 1
done
[[ -n "$HEALTH_BODY" ]] || fail "等待 /api/v1/health 超时"
printf '%s' "$HEALTH_BODY" | grep -Eq '"spec_hash"[[:space:]]*:[[:space:]]*"'"$EXPECTED_SPEC_HASH"'"' \
    || fail "健康接口缺少期望的 spec_hash=${EXPECTED_SPEC_HASH}：${HEALTH_BODY}"
printf '%s' "$HEALTH_BODY" | grep -Eq '"version"[[:space:]]*:[[:space:]]*"[^"]+"' \
    || fail "健康接口缺少 version：$HEALTH_BODY"
if [[ -n "${EXPECTED_VERSION:-}" ]]; then
    printf '%s' "$HEALTH_BODY" | grep -Eq '"version"[[:space:]]*:[[:space:]]*"'"$EXPECTED_VERSION"'"' \
        || fail "健康接口 version 不是期望值 ${EXPECTED_VERSION}：${HEALTH_BODY}"
fi
echo "    健康检查通过：$HEALTH_BODY"

echo "==> [4/5] 初始化管理员并验证登录"
BOOTSTRAP_BODY="$(docker exec "$CONTAINER" curl -fsS -m 10 \
    -H 'Content-Type: application/json' \
    -d '{"username":"smoke","password":"smoke-pass-123"}' \
    http://127.0.0.1:3000/api/v1/auth/bootstrap)"
printf '%s' "$BOOTSTRAP_BODY" | grep -q '"username":"smoke"' \
    || fail "管理员初始化响应异常：$BOOTSTRAP_BODY"
LOGIN_BODY="$(docker exec "$CONTAINER" curl -fsS -m 10 \
    -H 'Content-Type: application/json' \
    -d '{"username":"smoke","password":"smoke-pass-123"}' \
    http://127.0.0.1:3000/api/v1/auth/login)"
printf '%s' "$LOGIN_BODY" | grep -q '"success":true' \
    || fail "登录响应异常：$LOGIN_BODY"
echo "    登录通过"

echo "==> [5/5] 校验静态前端与 SPA 回退"
INDEX_HTML="$(docker exec "$CONTAINER" curl -fsS -m 5 http://127.0.0.1:3000/)"
printf '%s' "$INDEX_HTML" | grep -q 'id="root"' || fail "首页不是静态前端 index.html"
DEEP_HTML="$(docker exec "$CONTAINER" curl -fsS -m 5 http://127.0.0.1:3000/library/1)"
printf '%s' "$DEEP_HTML" | grep -q 'id="root"' || fail "深层路由未回退到静态前端 index.html"

echo "==> 镜像冒烟全部通过：$IMAGE"
