# 不声明 syntax 指令：本文件只用多阶段、COPY --from、$BUILDPLATFORM 这些
# BuildKit 内置前端就支持的特性。声明了反而要求每次构建先从 Docker Hub 拉
# frontend 镜像，网络不畅时整个构建会卡在第一步（国内部署者尤其常见）。
# =============================================================================
# movieclaw 单容器镜像：Go 单二进制服务（API + 静态前端托管）+ nginx 前门。
#
# 设计要点（docs/rewrite-go/m6-plan.md M6.3）：
#   - 服务端 CGO_ENABLED=0 交叉编译 linux/amd64 / linux/arm64，版本号经
#     -ldflags 注入 internal/buildinfo.Version
#   - 静态前端在构建期由 Node 打包成纯静态 SPA（scripts/build-web-static.mjs），
#     运行镜像不保留 Node 运行时；Go 进程通过 MOVIECLAW_WEB_DIR 托管 /app/web
#   - 运行镜像只保留必要外部依赖：jellyfin-ffmpeg7（ffmpeg/ffprobe）、seconv
#     （PGS 字幕转换）、Tesseract 语言包、字体与 nginx 前门；不带 Python/Node
#     运行时、NER/OCR/ASR 模型与旧插件运行时
#   - TMDB Key 通过构建参数烧进镜像（运行时可用环境变量覆盖）
#   - 对外只暴露一个端口（默认 3000，可用 MOVIECLAW_WEB_PORT 环境变量或应用内
#     「设置 → 应用设置」改），由容器内 nginx 前门接住，统一反代到 Go 后端
#   - 运行期数据全部落在 /app/data，挂载这一个卷即可持久化
#
# 构建（推荐用 scripts/build-image.sh，会自动带上版本号与 TMDB Key）：
#   docker build --build-arg VERSION=0.54.0 --build-arg TMDB_API_KEY=xxx -t movieclaw:latest .
#
# 国内网络加速（可选）：
#   --build-arg NPM_REGISTRY=https://registry.npmmirror.com
#   --build-arg GOPROXY=https://goproxy.cn,direct
#   --build-arg APT_MIRROR=mirrors.tuna.tsinghua.edu.cn
#   --build-arg SECONV_BASE=<Subtitle Edit Release 的镜像加速地址>
# =============================================================================

ARG VERSION=0.54.0

# ---------------------------------------------------------------------------
# 阶段 1：静态前端构建（含浏览器扩展 zip，供设置页下载）
# ---------------------------------------------------------------------------
# 前端产物是纯 JS，跨架构通用，因此固定在构建机原生架构上跑，交叉构建时
# 不经过 QEMU 模拟（快一个数量级）。
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS node-deps
ARG NPM_REGISTRY=https://registry.npmjs.org
ENV NEXT_TELEMETRY_DISABLED=1
RUN npm install -g pnpm@10
WORKDIR /build
# 源码要在 install 之前就位：extension 的 postinstall（wxt prepare）依赖 entrypoints/ 源码
COPY pnpm-workspace.yaml pnpm-lock.yaml package.json ./
COPY patches ./patches
COPY apps ./apps
# 网页主题插件（工作区成员）与静态前端构建脚本
COPY plugins/netflix ./plugins/netflix
COPY scripts/build-web-static.mjs ./scripts/build-web-static.mjs
COPY scripts/web-static ./scripts/web-static
RUN pnpm config set registry "$NPM_REGISTRY" && pnpm install --frozen-lockfile

# 浏览器扩展单独成阶段（设置页「浏览器插件」提供下载）。
FROM node-deps AS ext-builder
RUN pnpm ext:zip && pnpm ext:zip:firefox \
    && mkdir -p /out \
    && cp "$(ls -t apps/extension/.output/*-chrome.zip | head -1)" /out/movieclaw-extension.zip \
    && cp "$(ls -t apps/extension/.output/*-firefox.zip | head -1)" /out/movieclaw-extension-firefox.zip

FROM node-deps AS web-builder
COPY --from=ext-builder /out/movieclaw-extension.zip /out/movieclaw-extension-firefox.zip apps/web/public/extension/
# 输出重定向到文件、仅失败时回放：构建日志量大时避免 BuildKit 管道拥塞挂起。
RUN node scripts/build-web-static.mjs /out/web > /tmp/web-build.log 2>&1 || (cat /tmp/web-build.log; exit 1)

# ---------------------------------------------------------------------------
# 阶段 2：Go 服务端单二进制（CGO_ENABLED=0，按目标架构交叉编译）
# ---------------------------------------------------------------------------
# 基础镜像的 Go 版本必须 >= server/go.mod 的 go 指令：golang 官方镜像里
# GOTOOLCHAIN=local，够不到的版本不会自动下载工具链，只会直接失败。
FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS go-builder
ARG TARGETARCH
ARG GOPROXY=https://proxy.golang.org,direct
ARG VERSION
ENV GOTOOLCHAIN=local
WORKDIR /build/server
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
        go build -trimpath \
        -ldflags="-s -w -X github.com/movieclaw/movieclaw/server/internal/buildinfo.Version=$VERSION" \
        -o /out/movieclaw ./cmd/movieclaw

# ---------------------------------------------------------------------------
# 阶段 3：PGS 转换器（按目标架构选 Subtitle Edit seconv 官方产物）
# ---------------------------------------------------------------------------
# 这里只下载/校验/解包，不执行目标架构二进制，因此固定在构建机架构上跑，
# 交叉构建 amd64/arm64 时不需要 QEMU。SHA256 锁定 v5.1.0 官方 Release，
# 防下载镜像或上游资产被替换；LICENSE 随二进制一起进入最终镜像。
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS seconv-dist
ARG TARGETARCH
ARG SECONV_BASE=https://github.com/SubtitleEdit/subtitleedit/releases/download/v5.1.0
ARG APT_MIRROR=""
RUN if [ -n "$APT_MIRROR" ]; then \
        sed -i "s|deb.debian.org|$APT_MIRROR|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates \
    && rm -rf /var/lib/apt/lists/*
RUN case "$TARGETARCH" in \
        amd64) SECONV_ARCH=x64; SECONV_SHA=3354dfeb4452b0dd8a11d8f3066c31a3116e2cbc137f271ac6b7e4f91896ba11 ;; \
        arm64) SECONV_ARCH=ARM64; SECONV_SHA=ab58891abd54a1604fdf5956c340159bd2efbcaef8cf2c69d97fcc55b83b4718 ;; \
        *) echo "不支持的 seconv 目标架构：$TARGETARCH（仅 amd64/arm64）" >&2; exit 1 ;; \
    esac \
    && curl -fSL --retry 3 -o /tmp/seconv.tar.gz \
        "$SECONV_BASE/SeConv-Linux-$SECONV_ARCH.tar.gz" \
    && echo "$SECONV_SHA  /tmp/seconv.tar.gz" | sha256sum -c - \
    && mkdir -p /out \
    && tar -xzf /tmp/seconv.tar.gz -C /out \
    && chmod +x /out/seconv \
    && test -s /out/LICENSE

# ---------------------------------------------------------------------------
# 阶段 4：运行镜像（Debian slim，无 Python / Node / 旧插件运行时）
# ---------------------------------------------------------------------------
FROM debian:bookworm-slim

# - jellyfin-ffmpeg7：介质规格探测（ffprobe）、PGS 轨道抽取、网页播放器的转码与
#   直通。**不用 Debian 自带的 ffmpeg**：硬件加速覆盖不全（QSV/RKMPP/AMF 基本
#   没有），更关键的是没有 GPU 色调映射路径——软件 zscale+tonemap 转 4K HDR 是
#   幻灯片级性能。jellyfin-ffmpeg 维护着一批上游因优先级不同未合入的补丁，恰是
#   媒体库刚需：Intel VPP / CUDA / Metal tone-map、Dolby Vision 透传进 HLS、
#   libx265 fMP4 HLS 的 Safari 兼容修复、Atmos 透传、PGS 在硬件滤镜里叠加。
#   （详见 docs/design/web-player.md §5.3。改动这个包必须 bump runtime-version。）
# - tesseract-ocr + 常用字幕语言：seconv 的跨架构保底 OCR。覆盖简繁中、英、
#   日、韩、法、德、西、意、葡、俄；语言数据约增加 22MB（镜像展开后）。
#   预检仍会按 PGS 语言检测，未知语言不会回退到英语生成乱码
# - fontconfig + DejaVu：seconv 随附的 libSkiaSharp.so 依赖 Fontconfig；内置一套
#   跨架构字体也让构建期可以真正生成 PGS，再 OCR 回 SRT 验证完整调用链
# - libicu72：seconv 自包含 .NET 运行时仍需要 ICU 提供区域/Unicode 数据；
#   缺失时进程会在加载字幕格式类型前直接 FailFast
# - nginx：容器内统一前门，负责对外唯一端口、静态占位页与大文件反代
# - curl/ca-certificates：entrypoint 健康探测与 Docker HEALTHCHECK 使用
ARG APT_MIRROR=""
# Jellyfin 官方 apt 源。用源而不是硬编码 .deb 直链：apt 自己按目标架构取包，
# 交叉构建 amd64/arm64 不用维护两份文件名。国内网络可用 JELLYFIN_REPO 换镜像。
ARG JELLYFIN_REPO=https://repo.jellyfin.org
RUN if [ -n "$APT_MIRROR" ]; then \
        sed -i "s|deb.debian.org|$APT_MIRROR|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates gnupg \
    && install -d -m 0755 /etc/apt/keyrings \
    # 签名 key 优先从镜像站取，取不到回退官方站：常见加速镜像（如南京大学）
    # 只同步 debian/ 仓库本体、不带顶层 key 文件；key 只有 3KB，官方站再慢
    # 也拖得动（2026-08-23 NAS 实测：官方站 deb 只有 5KB/s，key 2 秒到手）
    && { curl -fsSL --retry 3 -o /tmp/jellyfin_team.gpg.key "$JELLYFIN_REPO/jellyfin_team.gpg.key" \
        || curl -fsSL --retry 3 -o /tmp/jellyfin_team.gpg.key https://repo.jellyfin.org/jellyfin_team.gpg.key; } \
    && gpg --dearmor -o /etc/apt/keyrings/jellyfin.gpg < /tmp/jellyfin_team.gpg.key \
    && rm /tmp/jellyfin_team.gpg.key \
    && echo "deb [signed-by=/etc/apt/keyrings/jellyfin.gpg] $JELLYFIN_REPO/debian bookworm main" \
        > /etc/apt/sources.list.d/jellyfin.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        libstdc++6 jellyfin-ffmpeg7 fontconfig fonts-dejavu-core libicu72 nginx \
        tesseract-ocr \
        tesseract-ocr-eng tesseract-ocr-chi-sim tesseract-ocr-chi-tra \
        tesseract-ocr-jpn tesseract-ocr-kor \
        tesseract-ocr-fra tesseract-ocr-deu tesseract-ocr-spa \
        tesseract-ocr-ita tesseract-ocr-por tesseract-ocr-rus \
    && rm -rf /var/lib/apt/lists/*

# jellyfin-ffmpeg 装在自己的目录里，不占用 /usr/bin/ffmpeg。放进 PATH 即可让
# 所有调用点（media_probe、字幕抽取、转码会话、硬件自检）按名字找到它。
ENV PATH="/usr/lib/jellyfin-ffmpeg:${PATH}"

# PGS OCR：每个多架构镜像只带与自身匹配的一份 seconv，不在运行时下载。
COPY --from=seconv-dist /out /opt/movieclaw/seconv
COPY docker/subtitle-smoke-test.sh /usr/local/bin/movieclaw-subtitle-smoke-test
# 构建期就在目标架构执行真实 PGS → SRT：架构、延迟加载的动态库、字体、
# ffmpeg 或任一承诺的语言包不完整时，直接阻断镜像产出。
RUN chmod +x /usr/local/bin/movieclaw-subtitle-smoke-test \
    && /usr/local/bin/movieclaw-subtitle-smoke-test

WORKDIR /app

# 基线 Go 服务端二进制与静态前端产物（overlay 更新时 entrypoint 会改指
# data/updates/versions/v<ver>/ 下的 movieclaw 与 web/）。
COPY --from=go-builder /out/movieclaw ./bin/movieclaw
COPY --from=web-builder /out/web ./web
# 基线版本号：应用内回滚据此找到「离开镜像基线时」的自动备份。
ARG VERSION
RUN printf '%s\n' "$VERSION" > /app/VERSION

COPY docker/entrypoint.sh /entrypoint.sh
# 对外端口的解析脚本：entrypoint 与下面的 HEALTHCHECK 共用同一份逻辑，
# 保证「nginx 监听的口」和「健康检查探的口」永远一致（见脚本内注释）。
COPY docker/resolve-web-port.sh /resolve-web-port.sh
RUN chmod +x /entrypoint.sh /resolve-web-port.sh
# nginx 前门的配置模板（entrypoint 启动时渲染端口后拉起）与启动期占位页
COPY docker/nginx.conf.template /etc/movieclaw/nginx.conf.template
COPY docker/starting.html /usr/share/movieclaw/starting.html
# 构建期就校验一次渲染后的配置：模板写错不该等到用户容器起不来才发现
RUN mkdir -p /run/movieclaw \
    && sed -e "s|__WEB_PORT__|3000|g" -e "s|__API_PORT__|8000|g" \
        -e "s|__ASSETS_DIR__|/usr/share/movieclaw|g" \
        /etc/movieclaw/nginx.conf.template > /run/movieclaw/nginx.conf \
    && nginx -t -c /run/movieclaw/nginx.conf

# 运行时版本（依赖集合的代号，docker/runtime-version 是唯一事实源）：
# entrypoint 据此判断 data 卷上的应用内更新 overlay 与本镜像是否兼容，
# Release 产物的 manifest.requires_runtime 也取自同一个文件（构建脚本读取）。
# 凡是改动外部依赖（系统包、基础镜像、seconv/Tesseract/ffmpeg）或 entrypoint
# 契约，必须 bump docker/runtime-version 并发布新镜像。
COPY docker/runtime-version /etc/movieclaw-runtime

# TMDB API Key 在构建时烧入镜像（部署者可用同名环境变量覆盖）
ARG TMDB_API_KEY=""
ENV TMDB_API_KEY=${TMDB_API_KEY}

# 更新清单签名公钥（可选，base64 的 Ed25519 公钥）：烧入后应用内更新强制
# 验签（manifest.json.sig），防 Release/加速镜像被篡改。留空则不校验。
# 密钥对由 scripts/gen-release-signing-key.sh 生成。
ARG UPDATE_MANIFEST_PUBKEY=""
ENV UPDATE_MANIFEST_PUBKEY=${UPDATE_MANIFEST_PUBKEY}

ENV MOVIECLAW_SECONV_PATH=/opt/movieclaw/seconv/seconv

# 运行期数据（SQLite、日志、缓存、上传、密钥）全部落在这个目录
VOLUME /app/data

# 默认对外端口。改了端口（MOVIECLAW_WEB_PORT 或应用内设置）时这行不会跟着变，
# 它只是镜像元数据；bridge 部署真正决定映射的是 compose 的 ports。
EXPOSE 3000
# Jellyfin 兼容层的局域网自动发现（可选，docs/design/jellyfin-compat.md §3.1）。
# 同样只是元数据：让 NAS 图形界面把它列进端口映射；映射与否由用户决定——
# 宿主上已跑着 Jellyfin / Emby 时映射它会端口冲突。
EXPOSE 7359/udp

# 走对外端口打后端健康接口：验证 nginx 前门与 Go 服务。端口不能写死——用户
# 改过端口后仍要探到实际监听的那个口，否则容器会被判成 unhealthy。这里与
# entrypoint 共用 /resolve-web-port.sh 的解析结果。
HEALTHCHECK --interval=30s --timeout=5s --start-period=2m --retries=3 \
    CMD PORT="$(/resolve-web-port.sh | cut -d' ' -f1)"; curl -fsS -m 4 -o /dev/null "http://127.0.0.1:$PORT/api/v1/health"

ENTRYPOINT ["/entrypoint.sh"]
