#!/usr/bin/env bash
# 在 release/prod 上执行发布前的硬门禁。
set -euo pipefail
PROD_COMMIT="${1:?usage: preflight.sh <current-production-commit>}"
test "$(git branch --show-current)" = "release/prod" || { echo "必须切到 release/prod"; exit 1; }
test -z "$(git status --porcelain)" || { echo "工作区不干净，禁止发布"; git status --short; exit 1; }
git merge-base --is-ancestor "$PROD_COMMIT" HEAD || { echo "目标提交不包含生产基线 $PROD_COMMIT，禁止发布"; exit 1; }
grep -q '^1\.3\.' VERSION || { echo "VERSION 异常"; exit 1; }
echo "preflight OK: $(git rev-parse --short HEAD) $(cat VERSION)"
