#!/bin/bash
# =============================================================================
# movieclaw 容器入口：Go 单二进制服务 + nginx 前门。
#
# 进程模型：
#   - nginx 监听对外唯一端口（默认 3000，可经环境变量 MOVIECLAW_WEB_PORT 或
#     应用内「设置 → 应用设置」改，解析规则见 docker/resolve-web-port.sh），
#     容器启动第一件事就是拉起它，并在容器整个生命周期内常驻。路由见
#     docker/nginx.conf.template：/api/v1、/mcp 与 Jellyfin 命名空间直达
#     Go 后端，其余页面与静态资源也由 Go 进程托管（MOVIECLAW_WEB_DIR）；
#     启动/重启窗口内 nginx 回「正在启动」占位页与 503，端口永不消失。
#   - Go 后端（movieclaw 单二进制）监听容器内 127.0.0.1:8000，可经
#     MOVIECLAW_API_PORT 改内部端口以避开 host 网络下的宿主端口冲突。
#   - 后端以约定码 42 退出表示「设置页请求的重启」：只重启服务进程，保持
#     当前代码来源；重启失败升级为完整重启（重新解析 overlay）。
#   - 后端以约定码 43 退出表示「应用内更新/回退后的全量重启」：重新解析
#     代码来源并重启服务（nginx 常驻，端口变化时平滑 reload）。
#   - 异常退出前把原因写入 data 卷（updates/state/last-exit.json），后端下次
#     启动后读取并在 UI 外显——无人值守的自愈不能悄无声息。
#
# 代码来源解析（应用内更新机制，docs/design/in-app-update.md）：
#   镜像内 /app/bin/movieclaw 是基线二进制，永远完整可运行；
#   /app/data/updates/versions/v<ver>/ 是应用内更新下载的 overlay（data 卷上，
#   容器重建不丢），包含 movieclaw 与 manifest.json。本脚本启动时按
#   current → previous → 基线 的顺序解析出实际启动的二进制——更新从不覆盖
#   镜像内文件，只改变启动指向。
#   overlay 必须通过 manifest 完整性、runtime 兼容校验（requires_runtime 与
#   镜像的 /etc/movieclaw-runtime 一致）且未被标记 bad 才会被采用；启动后
#   短时间内连续失败 2 次的 overlay 会被标记为 bad 并自动回落。
#
# 本脚本烧在镜像里、无法应用内更新，因此只保留最小且稳定的逻辑：解析启动
# 指向、拉起进程、处理重启约定码与失败兜底。版本相关的复杂逻辑（下载/校验/
# 切换/回退）都在可更新的 Go 后端代码里（internal/update）。
#
# 测试钩子：`entrypoint.sh resolve` 只打印解析结果不拉进程；路径可用
# MOVIECLAW_APP_ROOT / MOVIECLAW_DATA_DIR / MOVIECLAW_RUNTIME_FILE 覆盖，
# 供 Go 镜像契约测试在临时目录里验证解析矩阵。
# =============================================================================
set -euo pipefail

APP_ROOT="${MOVIECLAW_APP_ROOT:-/app}"
DATA_DIR="${MOVIECLAW_DATA_DIR:-$APP_ROOT/data}"
RUNTIME_FILE="${MOVIECLAW_RUNTIME_FILE:-/etc/movieclaw-runtime}"
UPDATES_DIR="${MOVIECLAW_UPDATES_DIR:-$DATA_DIR/updates}"
STATE_DIR="$UPDATES_DIR/state"
WEB_PORT_FILE="${MOVIECLAW_WEB_PORT_FILE:-$DATA_DIR/config/web-port}"
export MOVIECLAW_WEB_PORT_FILE="$WEB_PORT_FILE"
# overlay 启动失败的判定窗口与次数：启动后不足 GRACE 秒即退出算「启动失败」，
# 同一版本连续失败 MAX 次即标记 bad 并回落。
STARTUP_GRACE_SECONDS="${MOVIECLAW_STARTUP_GRACE_SECONDS:-60}"
MAX_STARTUP_FAILURES=2
API_STARTUP_TIMEOUT_SECONDS="${MOVIECLAW_API_STARTUP_TIMEOUT_SECONDS:-300}"
# 设置页请求重启时服务已运行过，应很快恢复；失败后升级为完整启动/回退。
API_RESTART_TIMEOUT_SECONDS="${MOVIECLAW_API_RESTART_TIMEOUT_SECONDS:-60}"
HEALTHCHECK_INTERVAL_SECONDS="${MOVIECLAW_HEALTHCHECK_INTERVAL_SECONDS:-10}"
HEALTHCHECK_FAILURE_THRESHOLD="${MOVIECLAW_HEALTHCHECK_FAILURE_THRESHOLD:-6}"
SHUTDOWN_GRACE_SECONDS="${MOVIECLAW_SHUTDOWN_GRACE_SECONDS:-20}"

# Go 服务内部监听口（只给 nginx 反代用；host 网络下也占用宿主端口）
API_PORT="${MOVIECLAW_API_PORT:-8000}"
if [[ ! "$API_PORT" =~ ^[0-9]{1,5}$ ]] || [ "$API_PORT" -lt 1 ] || [ "$API_PORT" -gt 65535 ]; then
    echo "[entrypoint] MOVIECLAW_API_PORT 非法：${API_PORT}，须为 1–65535 的端口。" >&2
    exit 1
fi

# 基线二进制与静态前端目录；overlay 命中时改指版本目录。
BASELINE_BIN="${MOVIECLAW_BASELINE_BIN:-$APP_ROOT/bin/movieclaw}"
BASELINE_WEB_DIR="${MOVIECLAW_BASELINE_WEB_DIR:-$APP_ROOT/web}"

API_HEALTH_URL="http://127.0.0.1:$API_PORT/api/v1/health"
# 对外完整链路探测：nginx → Go，即用户/Docker healthcheck 实际走的路径。
FRONT_HEALTH_URL=""

NGINX_BIN="${MOVIECLAW_NGINX_BIN:-nginx}"
NGINX_TEMPLATE="${MOVIECLAW_NGINX_TEMPLATE:-/etc/movieclaw/nginx.conf.template}"
NGINX_ASSETS_DIR="${MOVIECLAW_NGINX_ASSETS_DIR:-/usr/share/movieclaw}"
NGINX_RUN_DIR="${MOVIECLAW_NGINX_RUN_DIR:-/run/movieclaw}"
# 看门狗以此约定码退出；主循环会把它转换成容器失败退出，不能与后端的 42/43
# 重启约定混用。
HEALTH_WATCHDOG_EXIT_CODE=75

# 镜像的运行时版本（依赖集合的代号，见 docker/runtime-version）。
# 读不到或不是纯数字时置 0：任何 overlay 都不会匹配，等价于禁用 overlay。
if [ -r "$RUNTIME_FILE" ]; then
    RUNTIME_VERSION="$(tr -d '[:space:]' < "$RUNTIME_FILE")"
else
    RUNTIME_VERSION=0
fi
case "$RUNTIME_VERSION" in
    ''|*[!0-9]*) RUNTIME_VERSION=0 ;;
esac
export MOVIECLAW_RUNTIME_VERSION="$RUNTIME_VERSION"

# ---------------------------------------------------------------------------
# 对外端口解析
# ---------------------------------------------------------------------------
# 端口来源与优先级都在 resolve-web-port.sh 里（设置文件 > 环境变量 > 3000），
# Docker 的 HEALTHCHECK 调用的是同一个脚本——「nginx 监听的口」与「健康检查
# 探的口」必须永远是同一个。
_ENTRYPOINT_DIR="$(dirname -- "${BASH_SOURCE[0]}")"
PORT_RESOLVER="${MOVIECLAW_PORT_RESOLVER:-${_ENTRYPOINT_DIR%/}/resolve-web-port.sh}"
WEB_PORT=3000
WEB_PORT_SOURCE=default

# 端口能否真正绑定。这是「应用内改端口」唯一的安全阀：用户改端口用的正是这个
# Web 界面，新端口若起不来，他就再也进不来了。纯 shell 用 /dev/tcp 探测
# 127.0.0.1 上是否已有监听者（0.0.0.0 监听也覆盖 127.0.0.1）。
web_port_is_bindable() {
    local port="$1"
    if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
        echo "[entrypoint] 端口 $port 试绑失败：端口已被占用" >&2
        return 1
    fi
    return 0
}

apply_resolved_web_port() {
    local line
    line="$("$PORT_RESOLVER")" || line="3000 default"
    WEB_PORT="${line%% *}"
    WEB_PORT_SOURCE="${line##* }"
}

resolve_web_port() {
    if [ ! -r "$PORT_RESOLVER" ]; then
        echo "[entrypoint] 找不到端口解析脚本 ${PORT_RESOLVER}：本次退回默认端口 3000，MOVIECLAW_WEB_PORT 与应用内端口设置都不会生效（镜像可能不完整）。" >&2
    fi
    apply_resolved_web_port
    # 试绑只对"新"端口有意义：nginx 常驻，运行期（43 全量重启）重新解析出的
    # 端口若正是它当前监听的口，试绑必然失败，不能据此把好设置废弃掉
    if [ "$WEB_PORT_SOURCE" = "setting" ] && [ "$WEB_PORT" != "${NGINX_ACTIVE_PORT:-}" ] \
        && ! web_port_is_bindable "$WEB_PORT"; then
        echo "[entrypoint] 应用内设置的对外端口 $WEB_PORT 不可用，已废弃该设置并回落。" >&2
        mv -f "$WEB_PORT_FILE" "$WEB_PORT_FILE.rejected" 2>/dev/null || rm -f "$WEB_PORT_FILE"
        apply_resolved_web_port
    fi
    FRONT_HEALTH_URL="http://127.0.0.1:$WEB_PORT/api/v1/health"
}

# ---------------------------------------------------------------------------
# overlay 解析
# ---------------------------------------------------------------------------

# 版本号转文件名安全形式（bad 标记 / 失败计数的文件名）
sanitize() {
    printf '%s' "$1" | tr -c 'A-Za-z0-9._-' '_'
}

read_manifest_string() {
    local file="$1" key="$2"
    [ -r "$file" ] || return 0
    tr -d '\r\n' < "$file" \
        | sed -E -n "s/.*\"${key}\"[[:space:]]*:[[:space:]]*\"([^\"]*)\".*/\\1/p" \
        | head -n 1
}

read_manifest_number() {
    local file="$1" key="$2"
    [ -r "$file" ] || return 0
    tr -d '\r\n' < "$file" \
        | sed -E -n "s/.*\"${key}\"[[:space:]]*:[[:space:]]*(-?[0-9]+).*/\\1/p" \
        | head -n 1
}

# 校验一个 overlay 目录是否可用；可用则输出其版本号，否则输出空
overlay_version_if_valid() {
    local dir="$1"
    [ -d "$dir" ] || return 0
    local manifest="$dir/manifest.json"
    if [ ! -f "$manifest" ]; then
        echo "[entrypoint] overlay $dir 缺少 manifest.json，忽略该版本" >&2
        return 0
    fi
    if [ ! -f "$dir/movieclaw" ] || [ ! -x "$dir/movieclaw" ]; then
        echo "[entrypoint] overlay $dir 缺少可执行的 movieclaw，忽略该版本" >&2
        return 0
    fi
    if ! grep -Eq '"files"[[:space:]]*:' "$manifest"; then
        echo "[entrypoint] overlay $dir 的 manifest.json 不完整（缺少 files），忽略该版本" >&2
        return 0
    fi
    local version requires
    version="$(read_manifest_string "$manifest" version)"
    requires="$(read_manifest_number "$manifest" requires_runtime)"
    if [ -z "$version" ] || [ -z "$requires" ]; then
        echo "[entrypoint] overlay $dir 的 manifest.json 不完整，忽略该版本" >&2
        return 0
    fi
    case "$requires" in
        -*|'') echo "[entrypoint] overlay $dir 的 requires_runtime 非法，忽略该版本" >&2; return 0 ;;
    esac
    if [ "$RUNTIME_VERSION" -le 0 ]; then
        echo "[entrypoint] 无法读取镜像 runtime 版本（${RUNTIME_FILE}），忽略 overlay v$version" >&2
        return 0
    fi
    if [ "$requires" != "$RUNTIME_VERSION" ]; then
        echo "[entrypoint] overlay v$version 需要 runtime=${requires}，镜像为 runtime=${RUNTIME_VERSION}，忽略（需升级 Docker 镜像）" >&2
        return 0
    fi
    if [ -f "$STATE_DIR/bad-$(sanitize "$version")" ]; then
        echo "[entrypoint] overlay v$version 曾连续启动失败已标记为坏版本，忽略" >&2
        return 0
    fi
    echo "$version"
}

# 解析启动指向，结果写入全局变量并导出给子进程（后端靠这些感知运行形态）：
#   ACTIVE_SOURCE=overlay|baseline  ACTIVE_VERSION（overlay 时非空）
#   ACTIVE_CODE_ROOT（基线为 $APP_ROOT，overlay 为版本目录）
#   ACTIVE_BINARY（实际启动的 movieclaw 路径）
#   ACTIVE_WEB_DIR（静态前端根目录；overlay 自带 web/ 时优先用 overlay）
resolve_code() {
    ACTIVE_SOURCE=baseline
    ACTIVE_VERSION=""
    ACTIVE_CODE_ROOT="$APP_ROOT"
    ACTIVE_BINARY="$BASELINE_BIN"
    ACTIVE_WEB_DIR="$BASELINE_WEB_DIR"
    local link target version
    for link in current previous; do
        target="$UPDATES_DIR/$link"
        [ -e "$target" ] || continue
        version="$(overlay_version_if_valid "$target")"
        if [ -n "$version" ]; then
            ACTIVE_SOURCE=overlay
            ACTIVE_VERSION="$version"
            ACTIVE_CODE_ROOT="$(cd -P -- "$target" && pwd -P)"
            ACTIVE_BINARY="$ACTIVE_CODE_ROOT/movieclaw"
            if [ -d "$ACTIVE_CODE_ROOT/web" ]; then
                ACTIVE_WEB_DIR="$ACTIVE_CODE_ROOT/web"
            fi
            if [ "$link" = "previous" ]; then
                echo "[entrypoint] current 版本不可用，回退使用上一版本 v$version" >&2
            fi
            break
        fi
    done

    export MOVIECLAW_CODE_SOURCE="$ACTIVE_SOURCE"
    export MOVIECLAW_CODE_ROOT="$ACTIVE_CODE_ROOT"
    # 更新目录以 entrypoint 的 DATA_DIR 为唯一事实源导出给后端，堵死
    # 「更新装到 A 目录、启动解析 B 目录」的 split-brain
    export MOVIECLAW_UPDATES_DIR="$UPDATES_DIR"
    export MOVIECLAW_APP_ROOT="$APP_ROOT"
    export MOVIECLAW_WEB_DIR="$ACTIVE_WEB_DIR"
    if [ -n "$ACTIVE_VERSION" ]; then
        export MOVIECLAW_OVERLAY_VERSION="$ACTIVE_VERSION"
    else
        unset MOVIECLAW_OVERLAY_VERSION || true
    fi
}

# 测试钩子：只解析并打印结果，不拉起任何进程
if [ "${1:-}" = "resolve" ]; then
    resolve_code
    resolve_web_port
    echo "source=$ACTIVE_SOURCE"
    echo "version=$ACTIVE_VERSION"
    echo "code_root=$ACTIVE_CODE_ROOT"
    echo "binary=$ACTIVE_BINARY"
    echo "web_dir=$ACTIVE_WEB_DIR"
    echo "runtime=$RUNTIME_VERSION"
    echo "web_port=$WEB_PORT"
    echo "web_port_source=$WEB_PORT_SOURCE"
    echo "api_port=$API_PORT"
    exit 0
fi

# ---------------------------------------------------------------------------
# 进程管理
# ---------------------------------------------------------------------------

cd "$APP_ROOT"

API_PID=""
WATCHDOG_PID=""
NGINX_PID=""
NGINX_ACTIVE_PORT=""
SHUTTING_DOWN=0
START_FAILURE_CODE=1
START_FAILURE_UPTIME=0
START_FAILURE_IS_TIMEOUT=0
WAIT_FAILURE_CODE=1
WAIT_TIMED_OUT=0

process_is_running() {
    local pid="${1:-}"
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

# HTTP 成功且响应包含 spec_hash / version 才是"就绪"：Go 服务可能已监听但
# 尚未完成初始化；只探 TCP 端口不够。看门狗同样使用这份探测。
probe_health() {
    local body
    body="$(curl -fsS -m 2 "$1" 2>/dev/null)" || return 1
    printf '%s' "$body" | grep -Eq '"spec_hash"[[:space:]]*:[[:space:]]*"[^"]+"' || return 1
    printf '%s' "$body" | grep -Eq '"version"[[:space:]]*:[[:space:]]*"[^"]+"' || return 1
    return 0
}

render_nginx_config() {
    mkdir -p "$NGINX_RUN_DIR"
    sed -e "s|__WEB_PORT__|$WEB_PORT|g" -e "s|__API_PORT__|$API_PORT|g" \
        -e "s|__ASSETS_DIR__|$NGINX_ASSETS_DIR|g" \
        "$NGINX_TEMPLATE" > "$NGINX_RUN_DIR/nginx.conf"
}

start_nginx() {
    echo "[entrypoint] 启动前门 (nginx, 0.0.0.0:$WEB_PORT)……"
    render_nginx_config
    "$NGINX_BIN" -c "$NGINX_RUN_DIR/nginx.conf" -g "daemon off;" &
    NGINX_PID=$!
    NGINX_ACTIVE_PORT="$WEB_PORT"
}

# 对外端口在运行期被改（应用内设置 + 43 全量重启重新解析出新端口）时：
# nginx 常驻、不随服务重启，必须自己换监听口——重新渲染配置后 reload。
ensure_nginx_port() {
    if [ "$NGINX_ACTIVE_PORT" = "$WEB_PORT" ] || ! process_is_running "$NGINX_PID"; then
        return 0
    fi
    render_nginx_config
    if "$NGINX_BIN" -c "$NGINX_RUN_DIR/nginx.conf" -s reload; then
        echo "[entrypoint] 前门已切换到新的对外端口 ${WEB_PORT}（原 ${NGINX_ACTIVE_PORT}）。"
        NGINX_ACTIVE_PORT="$WEB_PORT"
        FRONT_HEALTH_URL="http://127.0.0.1:$WEB_PORT/api/v1/health"
    else
        echo "[entrypoint] 前门切换到端口 $WEB_PORT 失败，仍在 $NGINX_ACTIVE_PORT 上服务。" >&2
        FRONT_HEALTH_URL="http://127.0.0.1:$NGINX_ACTIVE_PORT/api/v1/health"
    fi
}

stop_nginx() {
    if process_is_running "$NGINX_PID"; then
        kill "$NGINX_PID" 2>/dev/null || true
    fi
    if [ -n "$NGINX_PID" ]; then
        wait "$NGINX_PID" 2>/dev/null || true
    fi
    NGINX_PID=""
}

# 异常退出前把原因落盘（$STATE_DIR/last-exit.json）。容器随后会被 Docker 拉起，
# 后端启动后读取该文件，在「设置 → 关于与更新」向用户外显「上次发生过什么」。
# 正常停机与成功的 42/43 重启不写。
record_failure_exit() {
    local reason="$1" exit_code="$2" detail="$3"
    mkdir -p "$STATE_DIR" 2>/dev/null || return 0
    printf '{"ts": %s, "reason": "%s", "exit_code": %s, "detail": "%s"}\n' \
        "$(date +%s)" "$reason" "$exit_code" "$detail" \
        > "$STATE_DIR/last-exit.json" 2>/dev/null || true
}

describe_health_failure() {
    local url="$1" body code
    if body="$(curl -fsS -m 2 "$url" 2>/dev/null)"; then
        if printf '%s' "$body" | grep -Eq '"spec_hash"[[:space:]]*:[[:space:]]*"[^"]+"' \
            && printf '%s' "$body" | grep -Eq '"version"[[:space:]]*:[[:space:]]*"[^"]+"'; then
            echo "已恢复正常"
        else
            echo "响应缺少 spec_hash/version"
        fi
    else
        code="$(curl -sS -m 2 -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || true)"
        if [ -n "$code" ] && [ "$code" != "000" ]; then
            echo "HTTP $code"
        else
            echo "连接失败或超时"
        fi
    fi
}

# 在等待健康接口时同步观察进程是否提前退出，避免服务启动失败后还白等超时。
# WAIT_FAILURE_CODE 保存真实退出码；正常退出却未就绪也按失败码 1 处理。
wait_for_health() {
    local name="$1" pid="$2" url="$3" timeout="$4"
    local dep_name="${5:-}" dep_pid="${6:-}"
    local started now exit_code
    started="$(date +%s)"
    WAIT_FAILURE_CODE=1
    WAIT_TIMED_OUT=0

    while true; do
        if [ -n "$dep_pid" ] && ! process_is_running "$dep_pid"; then
            if wait "$dep_pid" 2>/dev/null; then
                exit_code=0
            else
                exit_code=$?
            fi
            WAIT_FAILURE_CODE="$exit_code"
            if [ "$WAIT_FAILURE_CODE" -eq 0 ]; then
                WAIT_FAILURE_CODE=1
            fi
            echo "[entrypoint] $dep_name 在${name}就绪前退出（exit=${exit_code}）。" >&2
            return 1
        fi
        if ! process_is_running "$pid"; then
            if wait "$pid" 2>/dev/null; then
                exit_code=0
            else
                exit_code=$?
            fi
            WAIT_FAILURE_CODE="$exit_code"
            if [ "$WAIT_FAILURE_CODE" -eq 0 ]; then
                WAIT_FAILURE_CODE=1
            fi
            echo "[entrypoint] $name 在就绪前退出（exit=${exit_code}）。" >&2
            return 1
        fi
        if probe_health "$url"; then
            echo "[entrypoint] $name 已就绪：$url"
            return 0
        fi
        now="$(date +%s)"
        if [ "$(( now - started ))" -ge "$timeout" ]; then
            WAIT_FAILURE_CODE=124
            WAIT_TIMED_OUT=1
            echo "[entrypoint] 等待 $name 就绪超过 ${timeout}s（${url}），停止本次启动。" >&2
            return 1
        fi
        sleep 1
    done
}

start_service() {
    echo "[entrypoint] 启动服务 (movieclaw, 127.0.0.1:$API_PORT)……来源：$ACTIVE_SOURCE${ACTIVE_VERSION:+ v$ACTIVE_VERSION}"
    API_START_TS="$(date +%s)"
    APP_HOST=127.0.0.1 APP_PORT="$API_PORT" \
        MOVIECLAW_DATA_DIR="$DATA_DIR" \
        MOVIECLAW_APP_ROOT="$APP_ROOT" \
        MOVIECLAW_UPDATES_DIR="$UPDATES_DIR" \
        MOVIECLAW_WEB_PORT_FILE="$WEB_PORT_FILE" \
        MOVIECLAW_WEB_DIR="$ACTIVE_WEB_DIR" \
        MOVIECLAW_RUNTIME_VERSION="$RUNTIME_VERSION" \
        MOVIECLAW_CODE_SOURCE="$ACTIVE_SOURCE" \
        MOVIECLAW_CODE_ROOT="$ACTIVE_CODE_ROOT" \
        "$ACTIVE_BINARY" &
    API_PID=$!
}

# 运行期看门狗验证两条链路：对外的「nginx → Go」与 Go 直连健康接口。
# Docker HEALTHCHECK 只能标记 unhealthy，restart policy 不会因该状态自动重启；
# 由入口脚本主动失败退出，Docker 才能可靠地拉起一个全新的进程组。
start_health_watchdog() {
    (
        local failures=0 reason segment failed_url
        while true; do
            sleep "$HEALTHCHECK_INTERVAL_SECONDS"
            if probe_health "$FRONT_HEALTH_URL" && probe_health "$API_HEALTH_URL"; then
                failures=0
                continue
            fi
            failures=$(( failures + 1 ))
            failed_url="$FRONT_HEALTH_URL"
            reason="$(describe_health_failure "$failed_url")"
            if probe_health "$API_HEALTH_URL"; then
                segment="后端直连正常，疑似 nginx 前门故障"
            else
                failed_url="$API_HEALTH_URL"
                reason="$(describe_health_failure "$failed_url")"
                segment="后端直连亦失败，疑似后端故障"
            fi
            echo "[entrypoint] 完整健康链路检查失败（$failures/${HEALTHCHECK_FAILURE_THRESHOLD}）：${failed_url}（原因：${reason}；${segment}）" >&2
            if [ "$failures" -ge "$HEALTHCHECK_FAILURE_THRESHOLD" ]; then
                echo "[entrypoint] 完整健康链路连续失败，停止容器以触发 Docker 重启。" >&2
                exit "$HEALTH_WATCHDOG_EXIT_CODE"
            fi
        done
    ) &
    WATCHDOG_PID=$!
}

stop_health_watchdog() {
    if process_is_running "$WATCHDOG_PID"; then
        kill "$WATCHDOG_PID" 2>/dev/null || true
    fi
    if [ -n "$WATCHDOG_PID" ]; then
        wait "$WATCHDOG_PID" 2>/dev/null || true
    fi
    WATCHDOG_PID=""
}

terminate_managed_processes() {
    local deadline now
    stop_health_watchdog
    if process_is_running "$API_PID"; then
        kill "$API_PID" 2>/dev/null || true
    fi
    deadline=$(( $(date +%s) + SHUTDOWN_GRACE_SECONDS ))
    while process_is_running "$API_PID"; do
        now="$(date +%s)"
        if [ "$now" -ge "$deadline" ]; then
            break
        fi
        sleep 1
    done
    if process_is_running "$API_PID"; then
        echo "[entrypoint] 进程 $API_PID 未在 ${SHUTDOWN_GRACE_SECONDS}s 内退出，强制终止。" >&2
        kill -KILL "$API_PID" 2>/dev/null || true
    fi
    if [ -n "$API_PID" ]; then
        wait "$API_PID" 2>/dev/null || true
    fi
    API_PID=""
}

# 启动服务并验证直连健康检查与对外前门链路。参数只在运行期 42 重启时使用
# 较短等待窗口；代码来源仍保持当前已解析版本，不会误切 overlay。
start_current_code() {
    local api_timeout="${1:-$API_STARTUP_TIMEOUT_SECONDS}"
    start_service
    if ! wait_for_health "后端" "$API_PID" "$API_HEALTH_URL" "$api_timeout"; then
        START_FAILURE_CODE="$WAIT_FAILURE_CODE"
        START_FAILURE_UPTIME=$(( $(date +%s) - API_START_TS ))
        START_FAILURE_IS_TIMEOUT="$WAIT_TIMED_OUT"
        return 1
    fi
    if ! wait_for_health "前门" "$API_PID" "$FRONT_HEALTH_URL" "$api_timeout" \
        "nginx" "$NGINX_PID"; then
        START_FAILURE_CODE="$WAIT_FAILURE_CODE"
        START_FAILURE_UPTIME=$(( $(date +%s) - API_START_TS ))
        START_FAILURE_IS_TIMEOUT="$WAIT_TIMED_OUT"
        return 1
    fi
    start_health_watchdog
    echo "[entrypoint] 服务已就绪，运行期健康看门狗已启动。"
    return 0
}

start_all() {
    resolve_code
    # 端口与代码来源一样每次全量启动都重新解析：设置页改端口正是通过 43
    # 全量重启生效的（42 只重启服务，端口自然不变）。
    resolve_web_port
    ensure_nginx_port
    start_current_code "$API_STARTUP_TIMEOUT_SECONDS"
}

# 设置页重启（42）的快速路径：只重启服务进程，代码来源保持当前已解析版本。
# nginx 常驻，对外端口不会消失；看门狗先停，避免重启窗口内的预期探测失败
# 被计成故障、把容器杀掉。
restart_service_keeping_nginx() {
    stop_health_watchdog
    start_service
    if ! wait_for_health "后端" "$API_PID" "$API_HEALTH_URL" "$API_RESTART_TIMEOUT_SECONDS"; then
        START_FAILURE_CODE="$WAIT_FAILURE_CODE"
        START_FAILURE_UPTIME=$(( $(date +%s) - API_START_TS ))
        START_FAILURE_IS_TIMEOUT="$WAIT_TIMED_OUT"
        return 1
    fi
    if ! wait_for_health "前门" "$API_PID" "$FRONT_HEALTH_URL" "$API_RESTART_TIMEOUT_SECONDS" \
        "nginx" "$NGINX_PID"; then
        START_FAILURE_CODE="$WAIT_FAILURE_CODE"
        START_FAILURE_UPTIME=$(( $(date +%s) - API_START_TS ))
        START_FAILURE_IS_TIMEOUT="$WAIT_TIMED_OUT"
        return 1
    fi
    start_health_watchdog
    echo "[entrypoint] 服务已重启并恢复就绪，运行期健康看门狗已启动。"
    return 0
}

# overlay 启动失败兜底：短时间内退出或就绪超时计一次失败，连续 MAX 次标记 bad。
# 返回 0 表示「已处理，调用方应重启全部进程再试」；返回 1 表示按真故障处理。
# 只对 overlay 生效——基线是镜像烧入的，起不来属于环境问题，必须外显。
handle_startup_failure() {
    local uptime="$1"
    local forced_timeout="${2:-0}"
    if [ "$ACTIVE_SOURCE" != "overlay" ]; then
        return 1
    fi
    local marker
    marker="$(sanitize "$ACTIVE_VERSION")"
    if [ "$uptime" -ge "$STARTUP_GRACE_SECONDS" ] && [ "$forced_timeout" -ne 1 ]; then
        # 稳定运行过一段时间后才挂：不是坏更新，清掉启动失败计数，按真故障处理
        rm -f "$STATE_DIR/failures-$marker"
        return 1
    fi
    mkdir -p "$STATE_DIR"
    local fail_file="$STATE_DIR/failures-$marker"
    # 只统计时间窗内的失败（1 小时）：不洁关机没有 wake 事件来清零计数，
    # 陈旧记录若原样累计会把相隔数周的两次孤立故障误标成坏版本。
    local now cutoff line
    now="$(date +%s)"
    cutoff=$(( now - 3600 ))
    if [ -f "$fail_file" ]; then
        : > "$fail_file.tmp"
        while IFS= read -r line; do
            case "$line" in
                ''|*[!0-9]*) ;;
                *) if [ "$line" -ge "$cutoff" ]; then echo "$line" >> "$fail_file.tmp"; fi ;;
            esac
        done < "$fail_file"
        mv "$fail_file.tmp" "$fail_file"
    fi
    echo "$now" >> "$fail_file"
    local count
    count="$(wc -l < "$fail_file" | tr -d '[:space:]')"
    if [ "$count" -ge "$MAX_STARTUP_FAILURES" ]; then
        touch "$STATE_DIR/bad-$marker"
        echo "[entrypoint] overlay v$ACTIVE_VERSION 启动后 ${uptime}s 内退出，已连续失败 $count 次：标记为坏版本并回落。" >&2
    else
        echo "[entrypoint] overlay v$ACTIVE_VERSION 启动后 ${uptime}s 内退出（第 $count 次），重试……" >&2
    fi
    return 0
}

# 基线是最后的兜底：连它都起不来，问题多半不在某个版本本身（慢机超时、数据库
# 被别的版本迁移过、环境故障），之前的坏版本判定已不可信。清掉标记，让 Docker
# 拉起的下一轮重新评估；真坏的版本会再次被标出来。
forget_bad_overlays_if_baseline_failed() {
    [ "$ACTIVE_SOURCE" = "baseline" ] || return 0
    local markers=("$STATE_DIR"/bad-*)
    [ -e "${markers[0]}" ] || return 0
    echo "[entrypoint] 镜像内置版本也无法启动：清除之前的坏版本标记，容器重启后重新尝试已安装的版本。" >&2
    rm -f "$STATE_DIR"/bad-* "$STATE_DIR"/failures-*
}

# 收到停止信号时把所有子进程（服务、看门狗、nginx）都带走，确保容器干净退出。
# SHUTTING_DOWN 标志让主循环把「停机导致的进程退出」与故障区分开。
trap 'SHUTTING_DOWN=1; kill "${API_PID:-}" "${WATCHDOG_PID:-}" "${NGINX_PID:-}" 2>/dev/null || true' TERM INT

# 统一处理首次启动、全量重启与 overlay 回退时的就绪失败。42/43 只有在服务
# 已就绪后才是合法重启请求；启动阶段出现它们说明该版本无法完成启动，必须和
# 其他失败一样计入 overlay 回退，不能无限重试。
boot_until_running() {
    while true; do
        if start_all; then
            return 0
        fi
        if [ "$SHUTTING_DOWN" -eq 1 ]; then
            return 1
        fi
        echo "[entrypoint] 启动阶段失败（exit=${START_FAILURE_CODE}），正在收尾。" >&2
        terminate_managed_processes
        if handle_startup_failure "$START_FAILURE_UPTIME" "$START_FAILURE_IS_TIMEOUT"; then
            continue
        fi
        forget_bad_overlays_if_baseline_failed
        return 1
    done
}

# 启动失败计数的衰减：进程稳定运行超过宽限期后清零该版本的计数。
clear_failures_if_seasoned() {
    if [ "$ACTIVE_SOURCE" = "overlay" ] && [ -n "$ACTIVE_VERSION" ] \
        && [ "$(( NOW - API_START_TS ))" -ge "$STARTUP_GRACE_SECONDS" ]; then
        rm -f "$STATE_DIR/failures-$(sanitize "$ACTIVE_VERSION")"
    fi
}

identify_exited_process() {
    EXITED_PID=""
    if ! process_is_running "$API_PID"; then
        EXITED_PID="$API_PID"
    elif ! process_is_running "$WATCHDOG_PID"; then
        EXITED_PID="$WATCHDOG_PID"
    elif ! process_is_running "$NGINX_PID"; then
        EXITED_PID="$NGINX_PID"
    fi
    [ -n "$EXITED_PID" ]
}

collect_exit_code() {
    local pid="$1"
    if wait "$pid" 2>/dev/null; then
        EXIT_CODE=0
    else
        EXIT_CODE=$?
    fi
}

wait_for_managed_process_exit() {
    if identify_exited_process; then
        collect_exit_code "$EXITED_PID"
        return
    fi
    if [ "${BASH_VERSINFO[0]}" -gt 5 ] \
        || { [ "${BASH_VERSINFO[0]}" -eq 5 ] && [ "${BASH_VERSINFO[1]}" -ge 1 ]; }; then
        EXITED_PID=""
        if wait -n -p EXITED_PID "$API_PID" "$WATCHDOG_PID" "$NGINX_PID"; then
            EXIT_CODE=0
        else
            EXIT_CODE=$?
        fi
        return
    fi
    if [ "${BASH_VERSINFO[0]}" -gt 4 ] \
        || { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -ge 3 ]; }; then
        if wait -n "$API_PID" "$WATCHDOG_PID" "$NGINX_PID"; then
            EXIT_CODE=0
        else
            EXIT_CODE=$?
        fi
        identify_exited_process || true
        return
    fi
    while process_is_running "$API_PID" && process_is_running "$WATCHDOG_PID" \
        && process_is_running "$NGINX_PID"; do
        if [ "$SHUTTING_DOWN" -eq 1 ]; then
            EXITED_PID=""
            return
        fi
        sleep 1
    done
    if identify_exited_process; then
        collect_exit_code "$EXITED_PID"
    fi
}

EXIT_CODE=143
# nginx 先于一切拉起并常驻：对外端口从此刻起就有人应答（启动期回占位页），
# 服务重启不再让端口消失。拉起前先解析对外端口。
resolve_web_port
start_nginx
if ! boot_until_running; then
    if [ "$SHUTTING_DOWN" -eq 1 ]; then
        EXIT_CODE=143
    else
        record_failure_exit startup_failure "$START_FAILURE_CODE" "启动阶段失败，应用未能完成就绪"
        EXIT_CODE="$START_FAILURE_CODE"
    fi
fi
while true; do
    if [ "$SHUTTING_DOWN" -eq 1 ] || [ -z "$API_PID" ]; then
        break
    fi
    wait_for_managed_process_exit
    NOW="$(date +%s)"
    clear_failures_if_seasoned
    if [ "$SHUTTING_DOWN" -eq 1 ]; then
        break
    fi
    if [ -z "$EXITED_PID" ] && kill -0 "$API_PID" 2>/dev/null && kill -0 "$NGINX_PID" 2>/dev/null; then
        break
    fi
    if [ "$EXITED_PID" = "$API_PID" ]; then
        if [ "$EXIT_CODE" -eq 42 ]; then
            echo "[entrypoint] 后端请求重启（exit=42），保持 nginx 常驻，重启服务进程……"
            if restart_service_keeping_nginx; then
                continue
            fi
            echo "[entrypoint] 服务重启后未能就绪，升级为完整重启。" >&2
            terminate_managed_processes
            if boot_until_running; then
                continue
            fi
            record_failure_exit startup_failure "$START_FAILURE_CODE" "设置页重启后应用未能重新就绪"
            EXIT_CODE="$START_FAILURE_CODE"
            break
        fi
        if [ "$EXIT_CODE" -eq 43 ]; then
            echo "[entrypoint] 应用请求全量重启（exit=43），重新解析代码来源并重启服务……"
            terminate_managed_processes
            if boot_until_running; then
                continue
            fi
            record_failure_exit startup_failure "$START_FAILURE_CODE" "更新或回退后的全量重启未能就绪"
            EXIT_CODE="$START_FAILURE_CODE"
            break
        fi
        if handle_startup_failure "$(( NOW - API_START_TS ))"; then
            terminate_managed_processes
            if boot_until_running; then
                continue
            fi
            record_failure_exit startup_failure "$START_FAILURE_CODE" "启动阶段失败，应用未能完成就绪"
            EXIT_CODE="$START_FAILURE_CODE"
            break
        fi
        record_failure_exit api_crash "$EXIT_CODE" "后端进程异常退出"
        break
    fi
    if [ "$EXITED_PID" = "$NGINX_PID" ]; then
        echo "[entrypoint] nginx 前门退出（exit=${EXIT_CODE}），停止容器。" >&2
        if [ "$EXIT_CODE" -eq 0 ]; then
            EXIT_CODE=1
        fi
        record_failure_exit nginx_crash "$EXIT_CODE" "nginx 前门进程异常退出"
        break
    fi
    if [ "$EXITED_PID" = "$WATCHDOG_PID" ]; then
        if [ "$EXIT_CODE" -eq "$HEALTH_WATCHDOG_EXIT_CODE" ]; then
            echo "[entrypoint] 完整健康链路持续失败，停止容器以触发 Docker 重启。" >&2
            EXIT_CODE=1
            record_failure_exit watchdog_unhealthy "$EXIT_CODE" "完整健康链路连续失败，容器主动退出等待自动拉起"
        else
            echo "[entrypoint] 健康看门狗意外退出（exit=${EXIT_CODE}），停止容器。" >&2
            if [ "$EXIT_CODE" -eq 0 ]; then
                EXIT_CODE=1
            fi
            record_failure_exit supervisor_error "$EXIT_CODE" "健康看门狗意外退出"
        fi
        break
    fi
    if [ "$SHUTTING_DOWN" -eq 1 ]; then
        break
    fi
    echo "[entrypoint] 无法确定退出的子进程，停止容器。" >&2
    EXIT_CODE=1
    record_failure_exit supervisor_error "$EXIT_CODE" "无法确定退出的子进程"
    break
done
echo "[entrypoint] 有进程退出（exit=${EXIT_CODE}），停止容器……"
terminate_managed_processes
stop_nginx
exit "$EXIT_CODE"
