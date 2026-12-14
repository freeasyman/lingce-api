#!/usr/bin/env bash
# 2027 定价切换 · 迁移校验脚本（只读）。
#
# 作用：在折算前后各跑一次，对照「单位分布 / 折算前后行数与金额 / 源单位是否清零 /
#       额度恒等式 / 客户总监是否被动过 / 订单门市价与折扣」。只执行 SELECT，不写库。
#
# 用法：
#   # 本机 dev（默认）
#   bash scripts/billing/verify-unit-switch.sh
#
#   # 指定库（生产只读盘点：用只读账号）
#   PGHOST=pgm-xxx PGPORT=5432 PGUSER=readonly PGDATABASE=lingce_prod BATCH=2027q1 \
#     bash scripts/billing/verify-unit-switch.sh
#
#   # 或者直接给连接串
#   DATABASE_URL='postgresql://...' BATCH=2027q1 bash scripts/billing/verify-unit-switch.sh
#
# 说明：
#   - BATCH 默认 2027q1，必须与 `cmd/billing-unit-switch -batch` 一致；
#   - psql 不在 PATH 时自动用 Homebrew libpq 的路径；
#   - 输出只读，退出码非 0 表示 SQL 执行失败（不代表数据不合规，数据要看 ③④ 两段）。

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SQL_FILE="$ROOT_DIR/scripts/billing/unit-switch-verify.sql"
BATCH="${BATCH:-2027q1}"

if ! command -v psql >/dev/null 2>&1; then
  if [[ -x /opt/homebrew/opt/libpq/bin/psql ]]; then
    export PATH="/opt/homebrew/opt/libpq/bin:$PATH"
  else
    echo "找不到 psql，请安装 libpq 或把它加入 PATH" >&2
    exit 1
  fi
fi

if [[ ! -f "$SQL_FILE" ]]; then
  echo "找不到校验 SQL：$SQL_FILE" >&2
  exit 1
fi

echo "==> 迁移校验：batch=$BATCH"
echo "==> SQL：$SQL_FILE"

if [[ -n "${DATABASE_URL:-}" ]]; then
  psql "$DATABASE_URL" -v batch="$BATCH" -f "$SQL_FILE"
else
  export PGHOST="${PGHOST:-127.0.0.1}"
  export PGPORT="${PGPORT:-5432}"
  export PGUSER="${PGUSER:-$(whoami)}"
  export PGDATABASE="${PGDATABASE:-lingce_dev}"
  psql -v batch="$BATCH" -f "$SQL_FILE"
fi
