# 发布规则（强制，所有 Agent 必读）

本仓库的**唯一生产发布源**是远程分支 `release/prod`。

## 禁止

- 禁止从 `dev`、功能分支、`HEAD`、本地工作区直接 `go build` 生产二进制；
- 禁止跳过 `release/prod` 的合并/发布记录；
- 禁止用默认 `go build`（会得到 `version=1.3.1`）；
- 禁止把未提交改动、临时 `cmd/tmp-*`、个人调试代码带进生产包。

## 发布流程

1. 功能完成后，先合并到 `release/prod`（或提交 PR 到该分支），不要直接操作生产；
2. 发布前确认工作区干净，并且目标提交包含当前生产修复；
3. 构建必须带版本和提交：

```bash
VERSION=<version> \
GIT_SHA=$(git rev-parse --short HEAD) \
RELEASE_NOTE=<note> \
bash scripts/build.sh
```

4. 部署前执行：

```bash
git merge-base --is-ancestor <上一个生产提交> HEAD
```

必须成立；否则说明会把生产回退。

5. 只部署带 `version` 和 `git_sha` 的产物；`/healthz` 或启动日志必须能对应到该提交。

详细说明见 `docs/RELEASE_PROD.md`。
