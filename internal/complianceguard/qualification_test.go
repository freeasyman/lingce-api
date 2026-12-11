package complianceguard

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestQualificationStatus 覆盖到期状态计算：过期 / 今天 / 30 天 / 31 天 / 无到期日。
func TestQualificationStatus(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 30, 0, 0, time.Local)
	date := func(y int, m time.Month, d int) *time.Time {
		value := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
		return &value
	}
	cases := []struct {
		name string
		due  *time.Time
		want string
	}{
		{"nil means long-term valid", nil, "normal"},
		{"yesterday expired", date(2026, 12, 10), "expired"},
		{"today expiring", date(2026, 12, 11), "expiring"},
		{"30 days expiring", date(2027, 1, 10), "expiring"},
		{"31 days normal", date(2027, 1, 11), "normal"},
		{"far future normal", date(2030, 1, 1), "normal"},
		{"long past expired", date(2025, 1, 1), "expired"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := qualificationStatus(tt.due, now); got != tt.want {
				t.Fatalf("qualificationStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNormalizeQualificationRequest 覆盖必填校验、长度校验、日期格式与默认占位。
func TestNormalizeQualificationRequest(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.Local)

	t.Run("person name required", func(t *testing.T) {
		if _, _, _, err := normalizeQualificationRequest(QualificationRequest{PersonName: "   "}, now); err == nil {
			t.Fatal("expected validation error for empty person_name")
		}
	})

	t.Run("too long person name", func(t *testing.T) {
		req := QualificationRequest{PersonName: strings.Repeat("医", 65)}
		if _, _, _, err := normalizeQualificationRequest(req, now); err == nil {
			t.Fatal("expected validation error for long person_name")
		}
	})

	t.Run("invalid valid_until", func(t *testing.T) {
		req := QualificationRequest{PersonName: "李医生", ValidUntil: "2026/12/31"}
		if _, _, _, err := normalizeQualificationRequest(req, now); err == nil {
			t.Fatal("expected validation error for invalid valid_until")
		}
	})

	t.Run("defaults and computed status", func(t *testing.T) {
		req := QualificationRequest{PersonName: " 李医生 ", MainDoctor: "", AdReview: "", ValidUntil: "2027-01-05"}
		normalized, validUntil, status, err := normalizeQualificationRequest(req, now)
		if err != nil {
			t.Fatalf("normalizeQualificationRequest() error = %v", err)
		}
		if normalized.PersonName != "李医生" {
			t.Fatalf("person_name = %q, want trimmed value", normalized.PersonName)
		}
		if normalized.MainDoctor != "—" || normalized.AdReview != "—" {
			t.Fatalf("empty main_doctor/ad_review should default to dash, got %q / %q", normalized.MainDoctor, normalized.AdReview)
		}
		if validUntil == nil || validUntil.Format(qualificationDateLayout) != "2027-01-05" {
			t.Fatalf("valid_until = %v, want 2027-01-05", validUntil)
		}
		if status != "expiring" {
			t.Fatalf("status = %q, want expiring (within 30 days)", status)
		}
	})

	t.Run("empty valid_until is allowed", func(t *testing.T) {
		normalized, validUntil, status, err := normalizeQualificationRequest(QualificationRequest{PersonName: "王医生"}, now)
		if err != nil {
			t.Fatalf("normalizeQualificationRequest() error = %v", err)
		}
		if validUntil != nil || status != "normal" || normalized.ValidUntil != "" {
			t.Fatalf("empty valid_until should stay nil/normal, got %v / %q", validUntil, status)
		}
	})

	t.Run("status ignores client value", func(t *testing.T) {
		// QualificationRequest 没有 status 字段，前端即使传 status 也不会进入计算。
		req := QualificationRequest{PersonName: "陈医生", ValidUntil: "2020-01-01"}
		_, _, status, err := normalizeQualificationRequest(req, now)
		if err != nil {
			t.Fatalf("normalizeQualificationRequest() error = %v", err)
		}
		if status != "expired" {
			t.Fatalf("status = %q, want expired computed from date", status)
		}
	})
}

// TestQualificationTenantIsolation 用真实 PostgreSQL 验证跨租户读写一律 not found。
//
// 设置 QUALIFICATION_TEST_DATABASE_URL（或 TEST_DATABASE_URL）后运行。
func TestQualificationTenantIsolation(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("QUALIFICATION_TEST_DATABASE_URL"))
	if url == "" {
		url = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if url == "" {
		t.Skip("set QUALIFICATION_TEST_DATABASE_URL for PostgreSQL integration tests")
	}
	ctx := context.Background()
	service, pool, err := newQualificationTestService(ctx, url)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	defer pool.Close()

	const tenantA int64 = 990001
	const tenantB int64 = 990002
	cleanup := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM compliance_qualifications WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
	}
	cleanup()
	defer cleanup()

	itemA, err := service.CreateQualification(ctx, tenantA, 0, QualificationRequest{PersonName: "甲租户医生", Scope: "外科"})
	if err != nil {
		t.Fatalf("create tenant A qualification: %v", err)
	}
	itemB, err := service.CreateQualification(ctx, tenantB, 0, QualificationRequest{PersonName: "乙租户医生", Scope: "口腔科"})
	if err != nil {
		t.Fatalf("create tenant B qualification: %v", err)
	}

	listA, err := service.ListQualifications(ctx, tenantA)
	if err != nil {
		t.Fatalf("list tenant A: %v", err)
	}
	if len(listA) != 1 || listA[0].PersonName != "甲租户医生" {
		t.Fatalf("tenant A list = %+v, want only item A", listA)
	}

	// 跨租户读取：A 的租户上下文读 B 的 ID，必须 not found。
	if _, err := service.GetQualification(ctx, tenantA, itemB.ID); !errors.Is(err, errQualificationNotFound) {
		t.Fatalf("cross-tenant get error = %v, want errQualificationNotFound", err)
	}

	// 跨租户更新：不得改动 B 的数据。
	if _, err := service.UpdateQualification(ctx, tenantA, 0, itemB.ID, QualificationRequest{PersonName: "越权改名"}); !errors.Is(err, errQualificationNotFound) {
		t.Fatalf("cross-tenant update error = %v, want errQualificationNotFound", err)
	}
	gotB, err := service.GetQualification(ctx, tenantB, itemB.ID)
	if err != nil {
		t.Fatalf("get tenant B after cross update: %v", err)
	}
	if gotB.PersonName != "乙租户医生" {
		t.Fatalf("tenant B person_name = %q, want unchanged", gotB.PersonName)
	}

	// 跨租户删除：不得删除 B 的数据。
	if err := service.DeleteQualification(ctx, tenantA, 0, itemB.ID); !errors.Is(err, errQualificationNotFound) {
		t.Fatalf("cross-tenant delete error = %v, want errQualificationNotFound", err)
	}
	if _, err := service.GetQualification(ctx, tenantB, itemB.ID); err != nil {
		t.Fatalf("tenant B item must survive cross-tenant delete: %v", err)
	}

	// 本租户删除后：列表为空，再次读取/删除均 not found。
	if err := service.DeleteQualification(ctx, tenantA, 0, itemA.ID); err != nil {
		t.Fatalf("delete tenant A qualification: %v", err)
	}
	listA, err = service.ListQualifications(ctx, tenantA)
	if err != nil {
		t.Fatalf("list tenant A after delete: %v", err)
	}
	if len(listA) != 0 {
		t.Fatalf("tenant A list after delete = %+v, want empty", listA)
	}
	if _, err := service.GetQualification(ctx, tenantA, itemA.ID); !errors.Is(err, errQualificationNotFound) {
		t.Fatalf("get deleted item error = %v, want errQualificationNotFound", err)
	}
	if err := service.DeleteQualification(ctx, tenantA, 0, itemA.ID); !errors.Is(err, errQualificationNotFound) {
		t.Fatalf("delete twice error = %v, want errQualificationNotFound", err)
	}
}

func newQualificationTestService(ctx context.Context, url string) (*Service, *pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, nil, err
	}
	return NewService(pool, nil), pool, nil
}
