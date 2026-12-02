# release/prod 发布主线（2026-12-02 建立）

## 结论

- 唯一可发布分支：`release/prod`
- 不允许从 `dev` / 功能分支 / 本地工作区直接发生产
- 所有功能 Agent 完成后合并到 `release/prod`，再统一构建发布

## 当前基线

```text
API release/prod 基点：6a9b5f0
Web release/prod 基点：dd8dcaad
```

当前生产 API 的 `1.3.1` 是外部未标识构建，**不是可信基线**；后续以 `release/prod` 的带版本构建为准。

## 强制规则

### 1. 代码

- 只允许从 `release/prod` 构建；
- 合并前必须把 `release/prod` 最新提交合入功能分支，解决冲突；
- 不允许多人各自直接替换生产二进制。

### 2. 版本

构建禁止使用默认版本号。必须显式传入：

```bash
VERSION=1.3.x GIT_SHA=$(git rev-parse --short HEAD) RELEASE_NOTE=<说明> bash scripts/build.sh
```

发布回执必须包含：

```text
version
git_sha
sha256
```

只看版本号不够，必须同时核对 git_sha。

### 3. 祖先检查

部署前必须执行：

```bash
git merge-base --is-ancestor <当前生产提交> <发布提交>
```

返回 0 才能继续；否则禁止部署。这是防止“功能分支回退生产修复”的硬门禁。

### 4. 数据库

- 迁移必须与 API 发布成对出现；
- 迁移清单写进发布说明；
- 生产 baseline 账本不完整时，不跑全量 `--migrate-only`，按发布说明逐条执行并备份；
- 回滚只回代码时，确认新增列/索引对旧代码无害。

### 5. 前端

- 只允许从 `release/prod` 构建的 dist 发布；
- 工作区有他人未提交改动时，必须用干净 worktree 构建；
- 禁止 `vite build` 后直接覆盖其他产品目录。

## 发布前自检

```bash
git status --short          # 必须没有发布范围外的改动
git log -1 --oneline        # 必须记录本次提交
git merge-base --is-ancestor <生产提交> HEAD
```

## 当前特殊状态

`/healthz` 当前为 `1.3.1`，来自 2026-12-02 10:32–10:56 的外部未标识替换；在 `release/prod` 完成一致构建并重新发布前，不要把它当作生产正确基线。
