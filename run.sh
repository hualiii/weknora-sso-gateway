#!/usr/bin/env bash
# 启动钉钉 SSO 网关。
#
#   ENV=local ./run.sh      # 本地环境（默认）
#   ENV=dev   ./run.sh      # 开发环境
#   ENV=test  ./run.sh      # 测试环境
#
# 配置全部来自 .env.<ENV>，切换环境只需要换这个变量，不用改代码。
# 前置条件：该环境对应的 WeKnora 已在运行。
set -euo pipefail
cd "$(dirname "$0")"

ENV="${ENV:-local}"
CONF=".env.${ENV}"

if [ ! -f "$CONF" ]; then
  echo "找不到 $CONF。可用环境：" >&2
  for f in .env.*; do
    case "$f" in *.bak|*.gateway) continue;; esac
    echo "  ${f#.env.}" >&2
  done
  exit 1
fi

if [ ! -x ./gw ]; then
  echo "未找到 ./gw，先执行 go build -o gw ./cmd/sso-gateway" >&2
  exit 1
fi

set -a
. "./$CONF"
set +a

# 告诉程序当前环境，未显式配置 DATA_DIR 时会落到 ./data/<env>
export ENV

# 数据目录按环境隔离：签名密钥、unionId 绑定记录互不干扰
DATA_DIR="${DATA_DIR:-./data/$ENV}"
mkdir -p "$DATA_DIR"
export DATA_DIR

echo "[run] ENV=$ENV  conf=$CONF  data=$DATA_DIR"
exec ./gw
