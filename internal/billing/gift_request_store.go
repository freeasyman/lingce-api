package billing

// 赠量单据的数据库读写（billing_gift_requests）。
//
// 只有三处写：提交（pending）、审批/驳回（状态流转）、发放（granted + 订单号）。
// 没有删除接口：单据是审计凭证，只能被状态推进，不能被抹掉。

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrGiftRequestNotFound 表示赠量单据不存在。
	ErrGiftRequestNotFound = errors.New("billing: gift request not found")
	// ErrGiftRequestExists 表示 request_no 撞号（极小概率，service 会重试）。
	ErrGiftRequestExists = errors.New("billing: gift request number exists")
)

const giftRequestColumnsSQL = `
       r.id, r.request_no, r.tenant_id, COALESCE(t.name, ''), r.product_code,
       COALESCE(pc.product_name, ''), r.unit, r.packs, r.quantity::text, r.amount::text, r.reason, r.status,
       r.applicant_id, r.applicant, r.approver_id, r.approver,
       COALESCE(to_char(r.approved_at, 'YYYY-MM-DD HH24:MI:SS'), ''),
       r.reject_reason,
       COALESCE(to_char(r.granted_at, 'YYYY-MM-DD HH24:MI:SS'), ''),
       r.grant_order_id,
       to_char(r.created_at, 'YYYY-MM-DD HH24:MI:SS')
FROM billing_gift_requests r
LEFT JOIN tenants t ON t.id = r.tenant_id
LEFT JOIN LATERAL (
    SELECT c.product_name
      FROM product_catalog c
     WHERE c.product_code = r.product_code AND c.product_name <> ''
     ORDER BY c.price_version DESC, c.id DESC
     LIMIT 1
) pc ON TRUE`

// scanGiftRequest 从一行结果扫描出单据。
func scanGiftRequest(scan func(dest ...any) error) (GiftRequest, error) {
	var item GiftRequest
	if err := scan(&item.ID, &item.RequestNo, &item.TenantID, &item.TenantName, &item.ProductCode,
		&item.ProductName, &item.Unit, &item.Packs, &item.Quantity, &item.Amount, &item.Reason, &item.Status,
		&item.ApplicantID, &item.Applicant, &item.ApproverID, &item.Approver,
		&item.ApprovedAt, &item.RejectReason, &item.GrantedAt, &item.GrantOrderID,
		&item.CreatedAt); err != nil {
		return GiftRequest{}, err
	}
	item.UnitLabel = UnitLabel(item.Unit)
	return item, nil
}

// InsertGiftRequest 写入一张待审批单据；request_no 冲突返回 ErrGiftRequestExists。
func (s *Store) InsertGiftRequest(ctx context.Context, input GiftRequestInsert) (GiftRequest, error) {
	row := s.pool.QueryRow(ctx, `
INSERT INTO billing_gift_requests
    (request_no, tenant_id, product_code, unit, packs, quantity, amount, reason, status, applicant_id, applicant)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8, $9, $10, $11)
RETURNING id`,
		input.RequestNo, input.TenantID, input.ProductCode, input.Unit, input.Packs,
		input.Quantity.String(), input.Amount.String(), input.Reason, GiftRequestPending, input.ApplicantID, input.Applicant)
	var id int64
	if err := row.Scan(&id); err != nil {
		if isUniqueViolation(err) {
			return GiftRequest{}, ErrGiftRequestExists
		}
		return GiftRequest{}, fmt.Errorf("insert gift request: %w", err)
	}
	return s.GetGiftRequest(ctx, id)
}

// GiftRequestInsert 是提交单据的落库入参（service 已校验并算好数量与金额）。
type GiftRequestInsert struct {
	RequestNo   string
	TenantID    int64
	ProductCode string
	Unit        string
	Packs       int
	Quantity    Decimal
	Amount      Decimal
	Reason      string
	ApplicantID int64
	Applicant   string
}

// GetGiftRequest 按 id 读一张单据。
func (s *Store) GetGiftRequest(ctx context.Context, id int64) (GiftRequest, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+giftRequestColumnsSQL+` WHERE r.id = $1`, id)
	item, err := scanGiftRequest(row.Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return GiftRequest{}, ErrGiftRequestNotFound
	}
	if err != nil {
		return GiftRequest{}, fmt.Errorf("get gift request: %w", err)
	}
	return item, nil
}

// ListGiftRequests 分页查询单据。
func (s *Store) ListGiftRequests(ctx context.Context, query GiftRequestQuery) ([]GiftRequest, int64, error) {
	filter := query.normalize()
	where := "WHERE ($1::bigint = 0 OR r.tenant_id = $1) AND ($2::text = '' OR r.status = $2)"
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM billing_gift_requests r `+where,
		query.TenantID, filter.Status).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count gift requests: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT `+giftRequestColumnsSQL+` `+where+`
ORDER BY r.created_at DESC, r.id DESC
LIMIT $3 OFFSET $4`, query.TenantID, filter.Status, filter.PageSize, (filter.Page-1)*filter.PageSize)
	if err != nil {
		return nil, 0, fmt.Errorf("list gift requests: %w", err)
	}
	defer rows.Close()
	items := make([]GiftRequest, 0, filter.PageSize)
	for rows.Next() {
		item, err := scanGiftRequest(rows.Scan)
		if err != nil {
			return nil, 0, fmt.Errorf("scan gift request: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate gift requests: %w", err)
	}
	return items, total, nil
}

// lockGiftRequestTx 在事务内锁住单据行（发放时防并发重复发放）。
func (s *Store) lockGiftRequestTx(ctx context.Context, tx pgx.Tx, id int64) (GiftRequest, error) {
	row := tx.QueryRow(ctx, `
SELECT id, request_no, tenant_id, product_code, unit, packs, quantity::text, amount::text, reason, status,
       applicant_id, applicant, approver_id, approver
FROM billing_gift_requests
WHERE id = $1
FOR UPDATE`, id)
	var item GiftRequest
	if err := row.Scan(&item.ID, &item.RequestNo, &item.TenantID, &item.ProductCode, &item.Unit,
		&item.Packs, &item.Quantity, &item.Amount, &item.Reason, &item.Status,
		&item.ApplicantID, &item.Applicant, &item.ApproverID, &item.Approver); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return GiftRequest{}, ErrGiftRequestNotFound
		}
		return GiftRequest{}, fmt.Errorf("lock gift request: %w", err)
	}
	return item, nil
}

// updateGiftRequestStatusTx 推进单据状态（只允许从期望状态出发，防并发跳步）。
func (s *Store) updateGiftRequestStatusTx(ctx context.Context, tx pgx.Tx, input GiftRequestStatusUpdate) (bool, error) {
	query := `
UPDATE billing_gift_requests
SET status = $2, updated_at = NOW()`
	args := []any{input.ID, input.Status}
	if input.ApproverID != 0 {
		args = append(args, input.ApproverID, input.Approver)
		query += fmt.Sprintf(", approver_id = $%d, approver = $%d", len(args)-1, len(args))
	}
	if input.Approve {
		query += ", approved_at = NOW()"
	}
	if input.RejectReason != "" {
		args = append(args, input.RejectReason)
		query += fmt.Sprintf(", reject_reason = $%d", len(args))
	}
	args = append(args, input.FromStatus)
	query += fmt.Sprintf("\nWHERE id = $1 AND status = $%d", len(args))
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("update gift request status: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GiftRequestStatusUpdate 是状态推进的入参。
type GiftRequestStatusUpdate struct {
	ID           int64
	Status       string
	FromStatus   string
	Approve      bool
	ApproverID   int64
	Approver     string
	RejectReason string
}

// markGiftRequestGrantedTx 发放成功后回填状态与订单号。
func (s *Store) markGiftRequestGrantedTx(ctx context.Context, tx pgx.Tx, id, orderID int64) error {
	tag, err := tx.Exec(ctx, `
UPDATE billing_gift_requests
SET status = $2, granted_at = NOW(), grant_order_id = $3, updated_at = NOW()
WHERE id = $1 AND status = $4`, id, GiftRequestGranted, orderID, GiftRequestApproved)
	if err != nil {
		return fmt.Errorf("mark gift request granted: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("mark gift request granted: 单据 %d 不处于 approved（并发发放？）", id)
	}
	return nil
}
