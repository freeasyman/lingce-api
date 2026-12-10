package billing

// 存量迁移的纯逻辑单测：折算取整（含最少 1）、含首尾天数、入参校验、幂等键格式。
// 不依赖数据库，随 `go test ./internal/billing/...` 一起跑。

import (
	"strings"
	"testing"
	"time"
)

func date(t *testing.T, raw string) time.Time {
	t.Helper()
	parsed, err := parseDateOnly(raw)
	if err != nil {
		t.Fatalf("解析日期 %q 失败: %v", raw, err)
	}
	return parsed
}

// 剩余天数含首尾：今天算第 1 天，旧到期日当天也算 1 天。
func TestLegacyRemainingDaysInclusive(t *testing.T) {
	cases := []struct {
		today  string
		expiry string
		want   int64
	}{
		// 方案文档 D1 的例子：2026-12-10 迁移，旧到期 2027-03-14 → 94 + 1 = 95 天。
		{"2026-12-10", "2027-03-14", 95},
		// 满一年 1/1 ~ 12/31 = 365 天。
		{"2026-01-01", "2026-12-31", 365},
		// 到期日就是明天：今天 + 明天 = 2 天。
		{"2026-12-10", "2026-12-11", 2},
		// 闰年 2/29 与 3/1 之间只有 1 个日历日。
		{"2028-02-29", "2028-03-01", 2},
	}
	for _, item := range cases {
		got := legacyRemainingDays(date(t, item.expiry), date(t, item.today))
		if got != item.want {
			t.Errorf("剩余天数 %s~%s = %d，期望 %d", item.today, item.expiry, got, item.want)
		}
	}
}

// 折算 = 标准档 × 剩余天数 ÷ 365，四舍五入取整，每单位最少 1。
func TestLegacyQuotaScale(t *testing.T) {
	cases := []struct {
		base Decimal
		days int64
		want string
	}{
		// 方案文档的例子：2500 份病历 × 95/365 = 650.68 → 651。
		{Decimal("2500"), 95, "651"},
		// 5000 轮质控 × 95/365 = 1301.37 → 1301。
		{Decimal("5000"), 95, "1301"},
		// 400 小时 × 95/365 = 104.11 → 104。
		{Decimal("400"), 95, "104"},
		// 恰好 .5 向上取整：round(365 × 1/365)=1；round(100 × 3.65) = 365。
		{Decimal("365"), 1, "1"},
		// 最少 1：2 天 × 很小的标准档，round(0.x) = 0 → 最少 1。
		{Decimal("5"), 2, "1"},
		// 满一年不折算。
		{Decimal("2500"), 365, "2500"},
	}
	for _, item := range cases {
		got, err := scaleQuotaWhole(item.base, item.days, 365)
		if err != nil {
			t.Fatalf("折算 %s × %d/365 失败: %v", item.base, item.days, err)
		}
		if got.String() != item.want {
			t.Errorf("折算 %s × %d/365 = %s，期望 %s", item.base, item.days, got, item.want)
		}
	}
}

// 入参校验：空勾选、空编码、重复编码去重、数量上限。
func TestMigrateLegacyRequestNormalize(t *testing.T) {
	if _, err := (MigrateLegacyRequest{}).normalize(); err == nil {
		t.Fatal("空产品清单应报错")
	}
	if _, err := (MigrateLegacyRequest{ProductCodes: []string{""}}).normalize(); err == nil {
		t.Fatal("空产品编码应报错")
	}
	normalized, err := (MigrateLegacyRequest{ProductCodes: []string{" Yingke ", "kehu", "YINGKE"}}).normalize()
	if err != nil {
		t.Fatalf("合法入参不应报错: %v", err)
	}
	if len(normalized.ProductCodes) != 2 || normalized.ProductCodes[0] != "yingke" || normalized.ProductCodes[1] != "kehu" {
		t.Fatalf("去重/归一化结果不对: %v", normalized.ProductCodes)
	}
	tooMany := make([]string, 0, maxActiveProducts+1)
	for index := 0; index <= maxActiveProducts; index++ {
		tooMany = append(tooMany, "p"+string(rune('a'+index%26))+string(rune('a'+index/26)))
	}
	if _, err := (MigrateLegacyRequest{ProductCodes: tooMany}).normalize(); err == nil {
		t.Fatal("超过产品数量上限应报错")
	}
}

// 幂等键不含批次：legacy:<租户>:<产品>:<单位>。
func TestLegacyGrantKey(t *testing.T) {
	key := legacyGrantKey(2, "tingxie", "record")
	if key != "legacy:2:tingxie:record" {
		t.Fatalf("幂等键格式不对: %s", key)
	}
	if strings.Contains(key, "MIG-") {
		t.Fatalf("幂等键不应包含批次号: %s", key)
	}
	// 同一产品重复迁移键不变，不同单位/产品键不同。
	if legacyGrantKey(2, "tingxie", "record") != legacyGrantKey(2, "tingxie", "record") {
		t.Fatal("同一产品单位幂等键应稳定")
	}
	if legacyGrantKey(2, "tingxie", "record") == legacyGrantKey(2, "tingxie", "round") {
		t.Fatal("不同单位幂等键应不同")
	}
	if legacyGrantKey(2, "tingxie", "record") == legacyGrantKey(3, "tingxie", "record") {
		t.Fatal("不同租户幂等键应不同")
	}
}
