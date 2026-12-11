package complianceguard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// 资质台账：人员资质的增删改查。
//
// 设计要点：
//   - 所有查询都必须带 tenant_id，且按 id::text 定位，跨租户一律当 404；
//   - status 不信任前端，写库前按 valid_until 计算，读取时再按当天实时计算；
//   - 删除统一软删除（deleted_at），列表查询排除已删除记录。
//
// 署名：DSH
// 时间：2026-12-11

var errQualificationNotFound = errors.New("qualification not found")

const qualificationDateLayout = "2006-01-02"

const qualificationSelectColumns = `
	id::text, tenant_id, person_name, role, scope, multi_site, tech,
	main_doctor, ad_review, status, note,
	to_char(valid_until, 'YYYY-MM-DD'),
	created_by, updated_by, created_at, updated_at
`

// ListQualifications 返回当前租户未删除的资质，按创建时间倒序。
func (s *Service) ListQualifications(ctx context.Context, tenantID int64) ([]Qualification, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+qualificationSelectColumns+`
		FROM compliance_qualifications
		WHERE tenant_id = $1 AND deleted_at IS NULL
		ORDER BY created_at DESC
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list compliance qualifications: %w", err)
	}
	defer rows.Close()

	items := make([]Qualification, 0)
	for rows.Next() {
		item, err := scanQualification(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate compliance qualifications: %w", err)
	}
	return items, nil
}

// GetQualification 按租户 + ID 查询一条资质，跨租户返回 not found。
func (s *Service) GetQualification(ctx context.Context, tenantID int64, id string) (*Qualification, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	row := s.pool.QueryRow(ctx, `
		SELECT `+qualificationSelectColumns+`
		FROM compliance_qualifications
		WHERE tenant_id = $1 AND id::text = $2 AND deleted_at IS NULL
	`, tenantID, strings.TrimSpace(id))
	item, err := scanQualification(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errQualificationNotFound
		}
		return nil, err
	}
	return item, nil
}

// CreateQualification 新增一条资质，status 由 valid_until 计算后写入快照。
func (s *Service) CreateQualification(ctx context.Context, tenantID, actorID int64, req QualificationRequest) (*Qualification, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	normalized, validUntil, status, err := normalizeQualificationRequest(req, time.Now())
	if err != nil {
		return nil, err
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO compliance_qualifications (
			tenant_id, person_name, role, scope, multi_site, tech, main_doctor,
			ad_review, status, note, valid_until, created_by, updated_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
		RETURNING id::text
	`, tenantID, normalized.PersonName, normalized.Role, normalized.Scope, normalized.MultiSite,
		normalized.Tech, normalized.MainDoctor, normalized.AdReview, status, normalized.Note,
		validUntil, nullableActorID(actorID)).Scan(&id)
	if err != nil {
		return nil, fmt.Errorf("create compliance qualification: %w", err)
	}
	return s.GetQualification(ctx, tenantID, id)
}

// UpdateQualification 全量更新一条资质；跨租户或已删除返回 not found。
func (s *Service) UpdateQualification(ctx context.Context, tenantID, actorID int64, id string, req QualificationRequest) (*Qualification, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	normalized, validUntil, status, err := normalizeQualificationRequest(req, time.Now())
	if err != nil {
		return nil, err
	}
	var changedID string
	err = s.pool.QueryRow(ctx, `
		UPDATE compliance_qualifications
		SET person_name = $3, role = $4, scope = $5, multi_site = $6, tech = $7,
		    main_doctor = $8, ad_review = $9, status = $10, note = $11,
		    valid_until = $12, updated_by = $13, updated_at = NOW()
		WHERE tenant_id = $1 AND id::text = $2 AND deleted_at IS NULL
		RETURNING id::text
	`, tenantID, strings.TrimSpace(id), normalized.PersonName, normalized.Role, normalized.Scope,
		normalized.MultiSite, normalized.Tech, normalized.MainDoctor, normalized.AdReview,
		status, normalized.Note, validUntil, nullableActorID(actorID)).Scan(&changedID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errQualificationNotFound
		}
		return nil, fmt.Errorf("update compliance qualification: %w", err)
	}
	return s.GetQualification(ctx, tenantID, changedID)
}

// DeleteQualification 软删除一条资质；跨租户或已删除返回 not found。
func (s *Service) DeleteQualification(ctx context.Context, tenantID, actorID int64, id string) error {
	if s.pool == nil {
		return fmt.Errorf("database pool is not configured")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE compliance_qualifications
		SET deleted_at = NOW(), updated_by = $3, updated_at = NOW()
		WHERE tenant_id = $1 AND id::text = $2 AND deleted_at IS NULL
	`, tenantID, strings.TrimSpace(id), nullableActorID(actorID))
	if err != nil {
		return fmt.Errorf("delete compliance qualification: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errQualificationNotFound
	}
	return nil
}

// normalizeQualificationRequest 做字段清洗、长度校验和到期日解析。
//
// 空字符串的 main_doctor / ad_review 统一落成占位符“—”，避免列表出现空白。
func normalizeQualificationRequest(req QualificationRequest, now time.Time) (QualificationRequest, *time.Time, string, error) {
	normalized := QualificationRequest{
		PersonName: strings.TrimSpace(req.PersonName),
		Role:       strings.TrimSpace(req.Role),
		Scope:      strings.TrimSpace(req.Scope),
		MultiSite:  strings.TrimSpace(req.MultiSite),
		Tech:       strings.TrimSpace(req.Tech),
		MainDoctor: strings.TrimSpace(req.MainDoctor),
		AdReview:   strings.TrimSpace(req.AdReview),
		ValidUntil: strings.TrimSpace(req.ValidUntil),
		Note:       strings.TrimSpace(req.Note),
	}
	if normalized.PersonName == "" {
		return normalized, nil, "", errors.New("人员姓名不能为空")
	}
	lengthChecks := []struct {
		name  string
		value string
		max   int
	}{
		{"人员姓名", normalized.PersonName, 64},
		{"角色", normalized.Role, 64},
		{"执业范围", normalized.Scope, 128},
		{"多点执业", normalized.MultiSite, 128},
		{"技术授权", normalized.Tech, 255},
		{"主诊医师", normalized.MainDoctor, 8},
		{"广告审查证明", normalized.AdReview, 128},
		{"备注", normalized.Note, 255},
	}
	for _, check := range lengthChecks {
		if utf8.RuneCountInString(check.value) > check.max {
			return normalized, nil, "", fmt.Errorf("%s不能超过 %d 个字符", check.name, check.max)
		}
	}
	if normalized.MainDoctor == "" {
		normalized.MainDoctor = "—"
	}
	if normalized.AdReview == "" {
		normalized.AdReview = "—"
	}

	var validUntil *time.Time
	if normalized.ValidUntil != "" {
		parsed, err := time.Parse(qualificationDateLayout, normalized.ValidUntil)
		if err != nil {
			return normalized, nil, "", errors.New("有效期格式应为 YYYY-MM-DD")
		}
		date := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, now.Location())
		validUntil = &date
		normalized.ValidUntil = date.Format(qualificationDateLayout)
	}
	return normalized, validUntil, qualificationStatus(validUntil, now), nil
}

// qualificationStatus 按到期日计算状态：已过期 < 今天，30 天内到期，其余正常。
func qualificationStatus(validUntil *time.Time, now time.Time) string {
	if validUntil == nil {
		return "normal"
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	due := time.Date(validUntil.Year(), validUntil.Month(), validUntil.Day(), 0, 0, 0, 0, now.Location())
	days := int(due.Sub(today).Hours() / 24)
	switch {
	case days < 0:
		return "expired"
	case days <= 30:
		return "expiring"
	default:
		return "normal"
	}
}

// qualificationStatusFromDate 把接口中的 Y-M-D 字符串换算成实时状态。
func qualificationStatusFromDate(value *string, now time.Time) string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "normal"
	}
	parsed, err := time.Parse(qualificationDateLayout, strings.TrimSpace(*value))
	if err != nil {
		return "normal"
	}
	date := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, now.Location())
	return qualificationStatus(&date, now)
}

func scanQualification(row interface{ Scan(...any) error }) (*Qualification, error) {
	var item Qualification
	if err := row.Scan(
		&item.ID, &item.TenantID, &item.PersonName, &item.Role, &item.Scope,
		&item.MultiSite, &item.Tech, &item.MainDoctor, &item.AdReview,
		&item.Status, &item.Note, &item.ValidUntil, &item.CreatedBy,
		&item.UpdatedBy, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return nil, err
	}
	item.Status = qualificationStatusFromDate(item.ValidUntil, time.Now())
	return &item, nil
}

// nullableActorID 把 0（调试/无登录）转成 NULL，保持 created_by/updated_by 语义干净。
func nullableActorID(actorID int64) any {
	if actorID <= 0 {
		return nil
	}
	return actorID
}
