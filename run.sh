#!/usr/bin/env bash
# 启动钉钉 SSO 网关。前置条件：WeKnora 已在 8081 上运行。
set -euo pipefail
cd "$(dirname "$0")"

if [ ! -x ./gw ]; then
  echo "未找到 ./gw，先执行 go build -o gw ." >&2
  exit 1
fi

set -a
. ./.env.gateway
set +a

exec ./gw
