#!/usr/bin/env bash
set -euo pipefail

# Optional environment variables:
#   DEPLOY_HOST               (default: root@8.140.246.26)
#   DEPLOY_REMOTE_DIR         (default: /opt/lingce/bin)
#   DEPLOY_SERVICE_NAME       (default: lingce-api)
#   DEPLOY_HEALTH_URL         (default: http://127.0.0.1:18080/healthz)
#   DEPLOY_REMOTE_MANUAL_DATA_DIR (default: /opt/lingce/data/manual)
#   DEPLOY_HEALTH_TIMEOUT_SEC (default: 30)
#   DEPLOY_LOG_PATH           (default: /var/log/lingce-deploy.log)
#   DEPLOY_ACTOR              (default: $USER)

REMOTE_HOST="${DEPLOY_HOST:-root@8.140.246.26}"
REMOTE_DIR="${DEPLOY_REMOTE_DIR:-/opt/lingce/bin}"
SERVICE_NAME="${DEPLOY_SERVICE_NAME:-lingce-api}"
HEALTH_URL="${DEPLOY_HEALTH_URL:-http://127.0.0.1:18080/healthz}"
MANUAL_DATA_DIR="${DEPLOY_REMOTE_MANUAL_DATA_DIR:-/opt/lingce/data/manual}"
HEALTH_TIMEOUT_SEC="${DEPLOY_HEALTH_TIMEOUT_SEC:-30}"
DEPLOY_LOG_PATH="${DEPLOY_LOG_PATH:-/var/log/lingce-deploy.log}"
DEPLOY_ACTOR="${DEPLOY_ACTOR:-${USER:-unknown}}"
LOCAL_BIN="bin/${SERVICE_NAME}"

VERSION="${VERSION:-$(cat VERSION 2>/dev/null || echo "1.0.6")}"
GIT_SHA="${GIT_SHA:-$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")}"
BUILD_TIME="${BUILD_TIME:-$(date -u '+%Y-%m-%dT%H:%M:%SZ')}"
RELEASE_NOTE="${RELEASE_NOTE:-迁移体系门禁上线：启动只校验版本，DB变更必须同步版本化迁移}"


# —— 分支门禁（2026-12-03 覆盖事故后加）——
# 生产二进制只有一份，任何部署都会整体替换。禁止从功能/验证分支直接部署，
# 否则会把别人已上线的功能挤掉（2026-12-03 1.3.57 覆盖 1.3.55 即此原因）。
CURRENT_BRANCH="$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
if [ "${ALLOW_BRANCH_DEPLOY:-0}" != "1" ] && [ "${CURRENT_BRANCH}" != "release/prod" ]; then
  echo "!! 拒绝部署：当前分支是 ${CURRENT_BRANCH}，生产只允许从 release/prod 构建。" >&2
  echo "   需要验证其他分支请用独立端口/环境；确需强制覆盖时设 ALLOW_BRANCH_DEPLOY=1。" >&2
  exit 1
fi
if git rev-parse --verify -q origin/release/prod >/dev/null 2>&1; then
  HEAD_SHA="$(git rev-parse HEAD)"
  REMOTE_SHA="$(git rev-parse origin/release/prod)"
  if [ "${HEAD_SHA}" != "${REMOTE_SHA}" ]; then
    echo "!! 拒绝部署：本地 HEAD (${HEAD_SHA:0:8}) 与 origin/release/prod (${REMOTE_SHA:0:8}) 不一致。" >&2
    echo "   先把 release/prod 推到远端再部署：git push origin release/prod。" >&2
    exit 1
  fi
  AHEAD="$(git log --oneline HEAD..origin/dev 2>/dev/null | wc -l | tr -d ' ')"
  if [ "${AHEAD}" != "0" ]; then
    echo "!! 注意：origin/dev 还有 ${AHEAD} 个提交没进 release/prod，部署会缺少这些功能。" >&2
    echo "   先合并：git checkout release/prod && git merge dev && git push" >&2
    exit 1
  fi
fi
echo "==> 分支门禁通过（${CURRENT_BRANCH}）"

echo "==> Building ..."
VERSION="${VERSION}" GIT_SHA="${GIT_SHA}" BUILD_TIME="${BUILD_TIME}" RELEASE_NOTE="${RELEASE_NOTE}" bash scripts/build.sh

echo "==> Uploading manual data to ${REMOTE_HOST}:${MANUAL_DATA_DIR} ..."
if [ ! -f "data/manual/manual.json" ]; then
  echo "!! 缺少 data/manual/manual.json，拒绝部署" >&2
  exit 1
fi
ssh "${REMOTE_HOST}" "mkdir -p '${MANUAL_DATA_DIR}'"
rsync -az --delete data/manual/ "${REMOTE_HOST}:${MANUAL_DATA_DIR}/"

echo "==> Uploading ${LOCAL_BIN} to ${REMOTE_HOST}:${REMOTE_DIR}/${SERVICE_NAME}.new ..."
ssh "${REMOTE_HOST}" "mkdir -p ${REMOTE_DIR}"
scp "${LOCAL_BIN}" "${REMOTE_HOST}:${REMOTE_DIR}/${SERVICE_NAME}.new"

echo "==> Deploying on ${REMOTE_HOST} ..."
ssh "${REMOTE_HOST}" \
  "REMOTE_DIR='${REMOTE_DIR}' SERVICE_NAME='${SERVICE_NAME}' HEALTH_URL='${HEALTH_URL}' HEALTH_TIMEOUT_SEC='${HEALTH_TIMEOUT_SEC}' DEPLOY_LOG_PATH='${DEPLOY_LOG_PATH}' DEPLOY_ACTOR='${DEPLOY_ACTOR}' VERSION='${VERSION}' GIT_SHA='${GIT_SHA}' BUILD_TIME='${BUILD_TIME}' RELEASE_NOTE='${RELEASE_NOTE}' bash -s" <<'REMOTE_SCRIPT'
set -euo pipefail

cd "${REMOTE_DIR}"
STAMP="$(date +%Y%m%d%H%M%S)"
BACKUP="${SERVICE_NAME}.bak.${STAMP}"

restart_service() {
  if command -v sudo >/dev/null 2>&1; then
    sudo systemctl restart "${SERVICE_NAME}"
  else
    systemctl restart "${SERVICE_NAME}"
  fi
}

append_deploy_log() {
  local status="$1"
  local line
  line="$(date '+%F %T') service=${SERVICE_NAME} version=${VERSION} release_note=${RELEASE_NOTE} git_sha=${GIT_SHA} build_time=${BUILD_TIME} actor=${DEPLOY_ACTOR} status=${status}"
  if [ -w "${DEPLOY_LOG_PATH}" ] || [ ! -e "${DEPLOY_LOG_PATH}" ]; then
    echo "${line}" >> "${DEPLOY_LOG_PATH}" || true
  elif command -v sudo >/dev/null 2>&1; then
    echo "${line}" | sudo tee -a "${DEPLOY_LOG_PATH}" >/dev/null || true
  fi
}

if [ -f "${SERVICE_NAME}" ]; then
  cp "${SERVICE_NAME}" "${BACKUP}"
fi

mv "${SERVICE_NAME}.new" "${SERVICE_NAME}"
chmod +x "${SERVICE_NAME}"

restart_service

ok=0
for _ in $(seq 1 "${HEALTH_TIMEOUT_SEC}"); do
  if curl -fsS "${HEALTH_URL}" >/dev/null 2>&1; then
    ok=1
    break
  fi
  sleep 1
done

if [ "${ok}" -eq 1 ]; then
  echo "==> Deploy success, health check passed: ${HEALTH_URL}"
  append_deploy_log "success"
  exit 0
fi

echo "==> Deploy failed, rolling back ..."
if [ -f "${BACKUP}" ]; then
  cp "${BACKUP}" "${SERVICE_NAME}"
  chmod +x "${SERVICE_NAME}"
  restart_service
fi

append_deploy_log "failed"

exit 1
REMOTE_SCRIPT

echo "==> Done"
