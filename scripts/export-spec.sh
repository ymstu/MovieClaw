#!/usr/bin/env bash
# 把冻结的 v0.54.0 OpenAPI spec 复制给 Go CLI 作为内嵌基线。
#
# 事实源是 server/contracts/openapi.json（Go 服务端 //go:embed 同一份文件）。
# cli/internal/spec/data/spec.json 是构建产物，不入 git；本地编译 CLI 或跑
# go test 前跑一次本脚本即可。
set -euo pipefail
cd "$(dirname "$0")/.."

SOURCE=server/contracts/openapi.json
CLI_COPY=cli/internal/spec/data/spec.json

mkdir -p "$(dirname "$CLI_COPY")"
cp "$SOURCE" "$CLI_COPY"
echo "已复制冻结基线 spec：$SOURCE → $CLI_COPY"
