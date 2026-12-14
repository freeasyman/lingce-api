// billing-entitlement-void 是死额度归档作废工具（第 2 批 · 死额度处置 A 方案）。
//
// 用途：折算后某个产品的旧额度没有任何新单位能承接（例：获客旧 hour 折成 person，
// 但获客 2027 价目只有 shot/record/video_script）。这批额度归档作废，客户按新订阅重开。
//
// 用法：
//
//	go run ./cmd/billing-entitlement-void -config ./configs/dev.toml -mode plan
//	go run ./cmd/billing-entitlement-void -config ./configs/dev.toml -mode apply \
//	    -batch deadquota-2027q1 -reason "获客旧小时折算产生的死额度，按 A 方案归档作废"
//	go run ./cmd/billing-entitlement-void -config ./configs/dev.toml -mode verify
//
// 安全约束：
//   - plan / verify 只读，任何环境可跑；
//   - apply 会写库，**只在 dev/本地**提供（生产不走程序化作废，走一次性脚本 + 人工确认）；
//   - apply 整批一个事务，逐行存档 + 写流水 + 清零标记 voided；
//   - 幂等：同一行已归档会跳过，重复执行不会重复扣减。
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

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/internal/store"
)

func main() {
	configPath := flag.String("config", "./configs/dev.toml", "path to TOML config file")
	dsnOverride := flag.String("dsn", "", "override database DSN (plan/verify only)")
	mode := flag.String("mode", "plan", "plan | apply | verify")
	batch := flag.String("batch", "", "void batch id (required for apply/verify)")
	reason := flag.String("reason", "", "作废原因（apply 必填）")
	product := flag.String("product", "", "只处理该产品（空 = 全部）")
	unit := flag.String("unit", "", "只处理该单位（空 = 全部）")
	tenants := flag.String("tenants", "", "comma-separated tenant ids (empty = all)")
	operator := flag.String("operator", "cli:billing-entitlement-void", "operator recorded in ledger/archive")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	modeName := strings.ToLower(strings.TrimSpace(*mode))
	if modeName != "plan" && modeName != "apply" && modeName != "verify" {
		fail("unknown -mode %q（可选 plan/apply/verify）", modeName)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fail("load config: %v", err)
	}
	// 与折算工具的 rollback 口径一致：写库只在 dev/本地提供，生产走一次性脚本 + 人工确认。
	if modeName == "apply" && strings.EqualFold(cfg.App.Env, "prod") {
		fail("prod 不提供程序化归档作废：请用 scripts/billing/entitlement-void-prod.sql 并人工确认")
	}
	// 写模式不接受 -dsn：否则用 dev 配置也能连到生产库，env=prod 的检查会被绕过。
	if modeName == "apply" && strings.TrimSpace(*dsnOverride) != "" {
		fail("apply 不接受 -dsn：请用声明 env=dev 的配置文件")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn := strings.TrimSpace(*dsnOverride)
	if dsn == "" {
		dsn = cfg.Database.DSN()
	}
	pool, err := store.NewPostgresPool(ctx, dsn, 2, 1)
	if err != nil {
		fail("connect database: %v", err)
	}
	defer pool.Close()

	filter := billing.VoidFilter{ProductCode: *product, Unit: *unit}
	if tenantIDs, err := parseTenantIDs(*tenants); err != nil {
		fail("%v", err)
	} else {
		filter.TenantIDs = tenantIDs
	}
	storeRow := billing.NewStore(pool)

	var result any
	switch modeName {
	case "plan", "verify":
		rows, err := storeRow.ListDeadQuotaRows(ctx, filter)
		if err != nil {
			fail("%s: %v", modeName, err)
		}
		result = map[string]any{"mode": modeName, "dead_quota_rows": len(rows), "rows": rows}
	case "apply":
		if strings.TrimSpace(*batch) == "" {
			fail("apply 必须显式给 -batch（作废批次，用于归档与对账）")
		}
		if strings.TrimSpace(*reason) == "" {
			fail("apply 必须显式给 -reason（作废原因要写进归档表）")
		}
		report, err := storeRow.VoidDeadQuota(ctx, billing.VoidInput{
			Batch: *batch, Reason: *reason, Operator: *operator, Filter: filter,
		})
		if err != nil {
			if errors.Is(err, billing.ErrVoidNothingToDo) {
				fmt.Fprintln(os.Stderr, "nothing to do：没有可作废的死额度行")
				os.Exit(0)
			}
			fail("apply: %v", err)
		}
		result = report
	}

	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fail("encode result: %v", err)
	}
	fmt.Println(string(encoded))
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

// fail 打印错误并以非 0 退出。
func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "billing-entitlement-void: "+format+"\n", args...)
	os.Exit(1)
}
