// billing-unit-switch 是 2027 定价切换的存量额度折算工具（第 1 批交付物的一部分）。
//
// 用法：
//
//	go run ./cmd/billing-unit-switch -config ./configs/dev.toml -mode inventory
//	go run ./cmd/billing-unit-switch -config ./configs/dev.toml -mode plan
//	go run ./cmd/billing-unit-switch -config ./configs/dev.toml -mode apply  -batch 2027q1
//	go run ./cmd/billing-unit-switch -config ./configs/dev.toml -mode verify -batch 2027q1
//	go run ./cmd/billing-unit-switch -config ./configs/dev.toml -mode rollback -batch 2027q1
//
// 安全约束：
//   - inventory / plan / verify 只读，任何环境都可以跑（生产只读盘点用它）；
//   - apply 会写库，配置 env=prod 时默认拒绝，必须显式 -allow-prod（发布窗口由人工确认）；
//   - **rollback 只在 dev/本地提供**：生产不提供程序化回滚。生产迁移的备份是
//     product_entitlements_unit_switch_archive（逐行存档折算前原值），需要回滚时走
//     scripts/billing/unit-switch-prod-rollback.sql（一次性脚本 + verify + 人工确认）；
//   - apply 整批一个事务，任何一行失败整体回滚，不会出现「一半 hour 一半 person」；
//   - 目标额度行必须带 period_id（继承源行，源行为空时取租户当前有效合同行；都没有则整批拒绝），
//     否则 contract.ProductActive 的 JOIN 失败，产品被判「未开通」，门户访问一律 403；
//   - verify 除对照金额外，还断言「无 active/paused 且 period_id 为 NULL 的额度行」与
//     「受影响 (tenant, product) 的 ProductActive 为 true」，任一不满足退出码非 0（发布门禁）；
//   - 幂等键含批次号：apply 重复执行不重复折算；dev 回滚用 switchr: 前缀反向冲销。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing/unitswitch"
	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/internal/store"
)

func main() {
	configPath := flag.String("config", "./configs/dev.toml", "path to TOML config file")
	dsnOverride := flag.String("dsn", "", "override database DSN (optional)")
	mode := flag.String("mode", "inventory", "inventory | plan | apply | verify | rollback")
	batch := flag.String("batch", "2027q1", "idempotency batch id (required for apply/rollback/verify)")
	operator := flag.String("operator", "cli:billing-unit-switch", "operator recorded in ledger/archive")
	allowProd := flag.Bool("allow-prod", false, "explicitly allow writing against env=prod")
	tenants := flag.String("tenants", "", "comma-separated tenant ids to limit the switch to (empty = all)")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.Load(*configPath)
	if err != nil {
		fail("load config: %v", err)
	}
	dsn := strings.TrimSpace(*dsnOverride)
	if dsn == "" {
		dsn = cfg.Database.DSN()
	}
	modeName := strings.ToLower(strings.TrimSpace(*mode))
	writes := modeName == "apply" || modeName == "rollback"
	// 生产不提供程序化回滚：回滚会整行删/回减目标额度，必须由人工按脚本逐条确认。
	if modeName == "rollback" && strings.EqualFold(cfg.App.Env, "prod") {
		fail("prod 不提供程序化回滚：折算前原值已逐行存档在 product_entitlements_unit_switch_archive；" +
			"生产回滚请用 scripts/billing/unit-switch-prod-rollback.sql（一次性脚本）+ verify + 人工确认")
	}
	// 写保护的唯一依据是配置文件里的 app.env。允许 -dsn 覆盖时，dev 配置可以连到生产库，
	// 于是 env=prod 的检查被整条绕过——所以 apply 不接受 -dsn，除非同时给了 -allow-prod。
	if modeName == "apply" && strings.TrimSpace(*dsnOverride) != "" && !*allowProd {
		fail("refusing to write with -dsn override: 请改用声明 env=prod 的配置文件（并加 -allow-prod 由人工确认），否则 dev 配置可以绕过生产写保护")
	}
	if writes && strings.EqualFold(cfg.App.Env, "prod") && !*allowProd {
		fail("refusing to write to env=prod without -allow-prod（生产折算必须在发布窗口由人工确认）")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := store.NewPostgresPool(ctx, dsn, 2, 1)
	if err != nil {
		fail("connect database: %v", err)
	}
	defer pool.Close()

	runner, err := unitswitch.NewRunner(pool, *batch, *operator)
	if err != nil {
		fail("%v", err)
	}
	if tenantIDs, err := parseTenantIDs(*tenants); err != nil {
		fail("%v", err)
	} else if len(tenantIDs) > 0 {
		runner = runner.ForTenants(tenantIDs...)
	}

	var result any
	switch modeName {
	case "inventory":
		result, err = runner.Inventory(ctx)
	case "plan":
		result, err = runner.Plan(ctx)
	case "apply":
		result, err = runner.Apply(ctx)
	case "verify":
		result, err = runner.Verify(ctx)
	case "rollback":
		result, err = runner.Rollback(ctx)
	default:
		fail("unknown -mode %q（可选 inventory/plan/apply/verify/rollback）", modeName)
	}
	if err != nil {
		if errors.Is(err, unitswitch.ErrNothingToDo) {
			fmt.Fprintln(os.Stderr, "nothing to do：没有需要折算/回滚的额度行（或该批次已执行）")
			os.Exit(0)
		}
		if errors.Is(err, unitswitch.ErrRollbackBlocked) {
			fail("回滚被拒绝：目标人次额度已被消耗，原样回滚会凭空多出额度；请用反向调整（AdjustQuota）处理")
		}
		fail("%s: %v", modeName, err)
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fail("encode result: %v", err)
	}
	fmt.Println(string(encoded))

	// verify 是发布门禁：报告照常打印，但 period_id / ProductActive 断言不通过时退出码非 0。
	if report, ok := result.(*unitswitch.VerifyReport); ok {
		if err := report.Validate(); err != nil {
			fail("%v", err)
		}
	}
}

// parseTenantIDs 解析 -tenants 逗号分隔的租户 id。
func parseTenantIDs(raw string) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	ids := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid tenant id %q", part)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// fail 打印错误并以非 0 退出（写库命令失败时不能静默成功）。
func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "billing-unit-switch: "+format+"\n", args...)
	os.Exit(1)
}
