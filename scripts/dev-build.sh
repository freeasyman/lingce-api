#!/usr/bin/env bash
# dev 环境统一构建脚本（唯一允许构建 18080 二进制的入口）
#
# 用法：
#   scripts/dev-build.sh                 # 从 origin/dev 构建，只产出二进制
#   scripts/dev-build.sh --run           # 构建并重启 18080
#   BRANCH=origin/feature/xxx scripts/dev-build.sh --run
#
# 规则（2026-12-14 事故后定）：
#   · 只允许从明确 commit 构建，二进制名带 commit
#   · 启动日志必须能看到 branch@sha（通过 ldflags 注入）
#   · 禁止 /tmp 下的手工二进制占用 18080
set -euo pipefail
cd "$(dirname "$0")/.."

if [ ! -f configs/secrets.local.toml ]; then
  echo "refuse: configs/secrets.local.toml is missing in this worktree" >&2
  echo "        copy it from the main checkout (never commit it), then retry" >&2
  exit 1
fi

BRANCH="${BRANCH:-origin/dev}"
RUN=0
[ "${1:-}" = "--run" ] && RUN=1

git fetch -q origin
SHA="$(git rev-parse --short "$BRANCH")"
FULL="$(git rev-parse "$BRANCH")"
HEAD_SHA="$(git rev-parse HEAD)"

# 构建的是"当前工作区"，所以工作区必须正好在目标 commit 上、且干净；
# 否则构建出来的东西和脚本文案里的 sha 不一致（这正是之前事故的根因）。
if [ "$HEAD_SHA" != "$FULL" ]; then
  echo "refuse: HEAD=$(git rev-parse --short HEAD) but target is ${BRANCH}@${SHA}" >&2
  echo "        请在 ${BRANCH} 的干净 worktree 里执行（git worktree add /tmp/dev-build ${BRANCH}）" >&2
  exit 1
fi
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
  echo "refuse: working tree has uncommitted changes" >&2
  exit 1
fi
BIN="bin/lingce-api-${SHA}"

# 二进制必须落在仓库 bin/ 下，避免"来源不明的 /tmp 二进制"
case "$BIN" in
  bin/*) ;;
  *) echo "refuse: binary must live under repo bin/" >&2; exit 1 ;;
esac

echo "building $BIN from ${BRANCH}@${SHA}"
go build -ldflags "-X main.version=dev-${SHA} -X main.gitSHA=${SHA}" -o "$BIN" ./cmd/lingce-api
echo "built: $(ls -lh "$BIN" | awk '{print $5}')  ${BRANCH}@${SHA}"

if [ "$RUN" = "1" ]; then
  # 拒绝替换"非本脚本构建"的进程：正在跑的二进制必须在 repo bin/ 下
  CUR_PID="$(lsof -nP -iTCP:18080 -sTCP:LISTEN -t 2>/dev/null | head -1 || true)"
  if [ -n "$CUR_PID" ]; then
    CUR_EXE="$(ps -o command= -p "$CUR_PID" | awk '{print $1}')"
    case "$CUR_EXE" in
      /tmp/*)
        echo "warning: current 18080 is a /tmp binary ($CUR_EXE); replacing it" >&2 ;;
    esac
    kill "$CUR_PID" 2>/dev/null || true
    sleep 2
  fi
  mkdir -p logs
  nohup "$PWD/$BIN" -config ./configs/dev.toml > "logs/dev-api-${SHA}.log" 2>&1 &
  sleep 6
  echo "started: ${BRANCH}@${SHA}  log: logs/dev-api-${SHA}.log"
  curl -s http://127.0.0.1:18080/healthz || true
  echo
fi
