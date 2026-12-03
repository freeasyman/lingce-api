# release/prod 发布主线（2026-12-02 建立）

> ⚠️ **部署前必读**
> 生产二进制只有一份（/opt/lingce/bin/lingce-api，服务 lingce-api:18080）。
> **任何一次部署都会整体替换它**——谁最后部署，生产就是谁的代码。
> 因此**禁止**从功能分支/验证分支直接构建替换生产：那样会把别人已上线的功能整块挤掉。
> 2026-12-03 10:03 就发生过一次：badge 验证分支构建的 1.3.57 覆盖了内容创作的 1.3.55，
> 结果样式目录、封面、配图规划等接口全部 404，页面显示"风格 0 / 排版 0"。
> 需要单独验证的分支，**用独立端口/独立环境**跑，不要动 18080。

## 结论

- 唯一可发布分支：`release/prod`
- 不允许从 `dev` / 功能分支 / 本地工作区直接发生产
- 所有功能 Agent 完成后合并到 `release/prod`，再统一构建发布

## 当前基线

```text
API release/prod 基点：d990841（2026-12-03 覆盖事故后基线；以 release/prod 最新提交为准）
Web release/prod 基点：29af21a9（2026-12-03 工牌检测原因展示）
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

## 6. 覆盖事故复盘与硬规则（2026-12-03）

```text
事故：10:03 生产被 1.3.57 覆盖，来源是 badge 验证分支的构建。
      该分支不含 1.3.55 的内容创作提交，替换后：
        /content-style/catalog            → 404
        /content-style/actions/article-*  → 404
        /content-topics/{id}/actions/ensure-form-structure → 404
      前端表现：出图样式 风格 0 / 排版 0 / 主题色 0，文章封面与配图无法生成。
处置：把 dev（内容创作 + badge 修复）合入 release/prod，发布 1.3.58 恢复。

硬规则（从本次起执行）：
1. 只能从 release/prod 构建部署；scripts/deploy.sh 已加分支门禁，
   当前分支不是 release/prod 会直接拒绝（确需覆盖时显式设 ALLOW_BRANCH_DEPLOY=1）。
2. 部署前必须 `git fetch origin` 并确认 release/prod 已包含 origin/dev 的最新提交；
   `git log --oneline HEAD..origin/dev` 必须为空。
3. 需要验证某分支的功能，用独立端口（如 18081）+ 独立 systemd 单元，
   验证通过后合入 release/prod 再统一发布。
4. 部署后必须核对 git_sha 与版本，并抽查一条本次改动的关键接口
   （如 /content-style/catalog 应返回 44 风格 / 43 版式 / 12 主题色）。
```
