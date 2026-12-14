package billing

// 赠量审批流的服务层：提交 → 审批/驳回 → 发放。
//
// 关键约束：
//   - 每一笔赠量都必须先有一张单据（申请人、对象机构、产品、单位、数量、理由）；
//   - 审批人与申请人不能是同一个运营账号；
//   - 发放只认 approved 单据，发放与订单/额度写在同一个事务里，单据回填 granted + 订单号；
//   - 发放幂等：已发放的单据再点一次不会重复发额度。

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// giftRequestNo 生成单据号：GF + 秒级时间 + 3 位随机（撞号由 InsertGiftRequest 返回错误后重试）。
func (s *InstitutionService) giftRequestNo() string {
	return fmt.Sprintf("GF%s%03d", s.service.now().Format("20060102150405"), s.service.orderNoRand(1000))
}

// CreateGiftRequest 提交一张赠量单据（pending）。
//
// 提交时就把「包数 × 包规格」算成具体数量并落库：审批人看到的是「送多少单位」，
// 而不是「送几个包」，避免价目调整后同一张单据算出来的数量变了。
func (s *InstitutionService) CreateGiftRequest(
	ctx context.Context, req GiftRequestCreate, adminID int64,
) (*GiftRequest, error) {
	req, err := req.normalize()
	if err != nil {
		return nil, err
	}
	if err := s.requireTenantAccess(ctx, req.TenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, req.TenantID)
	if err != nil {
		return nil, err
	}
	// 赠量是给已开通的正式客户的：提交时就拦住，避免批完发现发不出去。
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, err
	}
	if err := requireFormalInstitution(base); err != nil {
		return nil, err
	}
	index, _, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	product, ok := index[req.ProductCode]
	if !ok {
		return nil, invalidf("产品 %s 不在价目表中", req.ProductCode)
	}
	pack, err := product.selectIncrementPack(req.Unit)
	if err != nil {
		return nil, err
	}
	quantity, err := multiplyQuotaAmount(pack.Size, int64(req.Packs))
	if err != nil {
		return nil, err
	}
	// 单据金额 = Σ(包数 × 包价)（D-7：赠量按增量包定价记账）。与数量一样在提交时固化：
	// 审批人看到的就是最终入账的等价金额，价目调整不影响已提交单据。
	amountCents, err := giftSinglePackValueCents(pack, req.Packs)
	if err != nil {
		return nil, err
	}
	applicant := s.service.resolveOperator(ctx, adminID)

	for attempt := 0; attempt < 5; attempt++ {
		item, err := s.store.InsertGiftRequest(ctx, GiftRequestInsert{
			RequestNo:   s.giftRequestNo(),
			TenantID:    req.TenantID,
			ProductCode: product.Code,
			Unit:        pack.Unit,
			Packs:       req.Packs,
			Quantity:    quantity,
			Amount:      centsToDecimal(amountCents),
			Reason:      req.Reason,
			ApplicantID: adminID,
			Applicant:   applicant,
		})
		if errors.Is(err, ErrGiftRequestExists) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &item, nil
	}
	return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "赠量单据号生成冲突，请重试"}
}

// ApproveGiftRequest 审批通过：pending → approved。审批人不能是申请人。
func (s *InstitutionService) ApproveGiftRequest(
	ctx context.Context, requestID int64, decision GiftRequestDecision, adminID int64,
) (*GiftRequest, error) {
	current, err := s.store.GetGiftRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if current.Status != GiftRequestPending {
		return nil, invalidf("单据 %s 当前状态是 %s，只有待审批的单据可以审批", current.RequestNo, current.Status)
	}
	if current.ApplicantID == adminID {
		return nil, invalidf("申请人不能审批自己提交的赠量单据（%s）", current.RequestNo)
	}
	approver := s.service.resolveOperator(ctx, adminID)
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin gift approve transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	updated, err := s.store.updateGiftRequestStatusTx(ctx, tx, GiftRequestStatusUpdate{
		ID: requestID, Status: GiftRequestApproved, FromStatus: GiftRequestPending,
		Approve: true, ApproverID: adminID, Approver: approver,
	})
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, invalidf("单据 %s 状态已变化（并发审批？），请刷新后重试", current.RequestNo)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit gift approve transaction: %w", err)
	}
	item, err := s.store.GetGiftRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// RejectGiftRequest 驳回：pending → rejected（必须写驳回理由）。
func (s *InstitutionService) RejectGiftRequest(
	ctx context.Context, requestID int64, decision GiftRequestDecision, adminID int64,
) (*GiftRequest, error) {
	reason := strings.TrimSpace(decision.Reason)
	if reason == "" {
		return nil, invalidf("请填驳回理由")
	}
	current, err := s.store.GetGiftRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if current.Status != GiftRequestPending {
		return nil, invalidf("单据 %s 当前状态是 %s，只有待审批的单据可以驳回", current.RequestNo, current.Status)
	}
	approver := s.service.resolveOperator(ctx, adminID)
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin gift reject transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	updated, err := s.store.updateGiftRequestStatusTx(ctx, tx, GiftRequestStatusUpdate{
		ID: requestID, Status: GiftRequestRejected, FromStatus: GiftRequestPending,
		ApproverID: adminID, Approver: approver, RejectReason: reason,
	})
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, invalidf("单据 %s 状态已变化（并发审批？），请刷新后重试", current.RequestNo)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit gift reject transaction: %w", err)
	}
	item, err := s.store.GetGiftRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// GrantGiftRequest 发放：approved → granted，同时建赠送订单、加额度、写流水、回填单据。
//
// 整段一个事务：单据行先 FOR UPDATE，防止两个人同时点「发放」发出两份额度。
// 已发放的单据再调用直接返回当前机构（幂等），不会重复发。
func (s *InstitutionService) GrantGiftRequest(
	ctx context.Context, requestID int64, adminID int64,
) (*Institution, *GiftRequest, error) {
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin gift grant transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	request, err := s.store.lockGiftRequestTx(ctx, tx, requestID)
	if err != nil {
		return nil, nil, err
	}
	switch request.Status {
	case GiftRequestGranted:
		// 幂等：已经发过，直接返回（不再建订单、不再加额度）。
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, fmt.Errorf("commit gift grant noop: %w", err)
		}
		item, err := s.store.GetGiftRequest(ctx, requestID)
		if err != nil {
			return nil, nil, err
		}
		institution, err := s.GetInstitution(ctx, request.TenantID)
		return institution, &item, err
	case GiftRequestApproved:
		// 继续发放。
	default:
		return nil, nil, invalidf("单据 %s 当前状态是 %s，只有已审批的单据可以发放", request.RequestNo, request.Status)
	}

	base, err := s.store.GetInstitutionBase(ctx, request.TenantID)
	if err != nil {
		return nil, nil, err
	}
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, nil, err
	}
	if err := requireFormalInstitution(base); err != nil {
		return nil, nil, err
	}
	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, nil, err
	}
	product, ok := index[request.ProductCode]
	if !ok {
		return nil, nil, invalidf("产品 %s 不在价目表中", request.ProductCode)
	}
	pack, err := product.selectIncrementPack(request.Unit)
	if err != nil {
		return nil, nil, err
	}
	// 数量以单据为准（提交时已固化），不再按当前价目重算：
	// 价目若在审批期间调整，发放的仍是审批人看到的那笔数量。
	grants := []quotaPair{{Unit: request.Unit, Amount: request.Quantity}}
	// 等价金额同样以单据金额为准（D-7：提交时按 Σ(包数 × 包价) 固化），
	// 单据 / 发放订单 gift_amount / 报表三处一致；历史单据没有金额时退回当前包价口径兜底。
	equivalentCents, err := parseAmountCents(request.Amount)
	if err != nil {
		return nil, nil, fmt.Errorf("解析赠量单据金额失败: %w", err)
	}
	if equivalentCents <= 0 {
		equivalentCents, err = giftSinglePackValueCents(pack, request.Packs)
		if err != nil {
			return nil, nil, err
		}
	}
	reason := fmt.Sprintf("赠送：%s · 单据 %s · 申请人 %s · 审批人 %s",
		request.Reason, request.RequestNo, request.Applicant, request.Approver)
	approverID := request.ApproverID
	order, err := s.applyIncrementTx(ctx, tx, request.TenantID, incrementActionInput{
		Product:      product,
		Grants:       grants,
		OrderType:    OrderTypeGift,
		Total:        "0",
		Equivalent:   centsToDecimal(equivalentCents),
		Reason:       reason,
		LedgerSource: LedgerSourceGift,
		PriceVersion: priceVersion,
		AdminID:      adminID,
		ApprovedBy:   &approverID,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := s.store.markGiftRequestGrantedTx(ctx, tx, requestID, order.ID); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit gift grant transaction: %w", err)
	}
	item, err := s.store.GetGiftRequest(ctx, requestID)
	if err != nil {
		return nil, nil, err
	}
	institution, err := s.GetInstitution(ctx, request.TenantID)
	if err != nil {
		return nil, nil, err
	}
	return institution, &item, nil
}

// ListGiftRequests 分页查询赠量单据。
func (s *InstitutionService) ListGiftRequests(
	ctx context.Context, query GiftRequestQuery,
) (*GiftRequestPage, error) {
	items, total, err := s.store.ListGiftRequests(ctx, query)
	if err != nil {
		return nil, err
	}
	normalized := query.normalize()
	return &GiftRequestPage{Items: items, Total: total, Page: normalized.Page, PageSize: normalized.PageSize}, nil
}
