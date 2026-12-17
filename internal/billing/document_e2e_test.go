package billing_test

// 通知函文档的集成测试（真实 PostgreSQL）：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestInstitutionDocumentFlow -count=1 -v
//
// 覆盖：未开通 400 → 试用开通 → 生成 PDF（单页、>20KB）→ 重复生成保留旧版并递增编号
// → 列表新→旧 → 下载字节与落库一致 → 越权 403 → 不存在 404。

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	billingpdf "github.com/freeasyman/lingce-api/internal/billing/pdf"
)

var e2ePagePattern = regexp.MustCompile(`/Type\s*/Page\b`)

// assertLetterInfo 断言通知函信息盒里某标签的值（期限/费用两行）。
func assertLetterInfo(t *testing.T, letter *billingpdf.Letter, label, want string) {
	t.Helper()
	for _, row := range letter.InfoRows {
		if row.Label == label {
			if !strings.Contains(row.Value, want) {
				t.Fatalf("信息盒 %q 应为 %q，实际 %q", label, want, row.Value)
			}
			return
		}
	}
	t.Fatalf("信息盒缺少标签 %q: %+v", label, letter.InfoRows)
}

// assertLetterProduct 断言通知函产品表里某产品的额度文案。
func assertLetterProduct(t *testing.T, letter *billingpdf.Letter, productName, wantQuota string) {
	t.Helper()
	for _, row := range letter.Products {
		if row.Name == productName {
			if !strings.Contains(row.Quota, wantQuota) {
				t.Fatalf("产品 %q 额度应为 %q，实际 %q", productName, wantQuota, row.Quota)
			}
			return
		}
	}
	t.Fatalf("产品表缺少 %q: %+v", productName, letter.Products)
}

func TestInstitutionDocumentFlow(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx

	var documentsTable bool
	if err := env.pool.QueryRow(ctx, `SELECT to_regclass('public.tenant_documents') IS NOT NULL`).Scan(&documentsTable); err != nil {
		t.Fatalf("检查 tenant_documents 失败: %v", err)
	}
	if !documentsTable {
		t.Fatalf("tenant_documents 未建表，请先执行 20261112_010 迁移")
	}

	channelName := "文档渠道-" + env.suffix
	salesName := "文档销售-" + env.suffix
	var channelID int64
	if err := env.pool.QueryRow(ctx, `
INSERT INTO ops_organizations (name, type, status) VALUES ($1, 'agency', 'active') RETURNING id`, channelName).Scan(&channelID); err != nil {
		t.Fatalf("创建渠道失败: %v", err)
	}
	env.channelIDs = append(env.channelIDs, channelID)
	env.seedSales(channelID, salesName)
	institution := env.createInstitution("通知函测试眼科", "眼科", []string{"眼科"}, channelName, salesName)
	documents := billing.NewDocumentService(env.svc, billing.NewStore(env.pool))

	// 未开通：生成通知函返回 400（ValidationError），而不是 500。
	if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "trial"}); err == nil {
		t.Fatalf("未开通机构生成通知函应当失败")
	} else {
		var validation *billing.ValidationError
		if !errors.As(err, &validation) {
			t.Fatalf("未开通应返回 ValidationError（HTTP 400），实际 %T: %v", err, err)
		}
		if !strings.Contains(err.Error(), "尚未开通") {
			t.Fatalf("错误文案应说明未开通: %v", err)
		}
	}

	// 非法 kind 也是 400。
	if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "unknown"}); err == nil {
		t.Fatalf("非法 kind 应当失败")
	}

	trial, err := env.svc.ActivateTrial(ctx, institution.ID, billing.TrialActivationRequest{
		ProductCodes: []string{"tingxie", "hegui"}, Days: 14,
	}, env.adminID)
	if err != nil {
		t.Fatalf("试用开通失败: %v", err)
	}
	if !trial.Open {
		t.Fatalf("试用开通后机构应为已开通")
	}

	// 试用期内生成 → 试用开通通知函（函类型由机构当前状态决定，D-6）。
	first, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "trial"})
	if err != nil {
		t.Fatalf("生成试用通知函失败: %v", err)
	}
	year := time.Now().Year()
	if first.DocType != billing.DocTypeTrialNotice || first.Kind != "trial" {
		t.Fatalf("文档类型不对: %+v", first)
	}
	if !strings.HasPrefix(first.DocNo, fmt.Sprintf("LC-TR-%d-", year)) {
		t.Fatalf("试用编号格式不对: %s", first.DocNo)
	}
	if first.FileSize <= 20*1024 {
		t.Fatalf("PDF 体积 %d 字节，字体疑似没有内嵌", first.FileSize)
	}
	if first.GeneratedBy == "" {
		t.Fatalf("操作人不应为空")
	}
	// 试用函内容口径：标题/信息盒/费用/产品行都是试用口径（14 天 → 230 人次）。
	trialPreview, err := documents.Preview(ctx, first.ID, env.adminID)
	if err != nil {
		t.Fatalf("预览试用函失败: %v", err)
	}
	if trialPreview.Title != "试用开通通知函" || trialPreview.InfoSection != "试用信息" {
		t.Fatalf("试用函标题/信息盒不对: %+v", trialPreview)
	}
	assertLetterInfo(t, trialPreview, "试用费用", "¥ 0（试用期内不产生任何费用）")
	assertLetterProduct(t, trialPreview, "听写病历", "230 人次接诊")

	// 再生成一次：同机构同类型幂等返回同一份（一次开通只对应一份函，重排走 regenerate）。
	second, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "trial"})
	if err != nil {
		t.Fatalf("第二次生成失败: %v", err)
	}
	if second.ID != first.ID || second.DocNo != first.DocNo {
		t.Fatalf("同类型重复生成应返回同一份函: first=%+v second=%+v", first, second)
	}

	// 试用期内即使请求 kind=formal，函类型也由机构状态决定：仍返回试用函，不凭空出正式函。
	stillTrial, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"})
	if err != nil {
		t.Fatalf("试用期内请求正式函失败: %v", err)
	}
	if stillTrial.ID != first.ID {
		t.Fatalf("试用期内不应生成正式开通函: %+v", stillTrial)
	}

	// 转正（试用转正式，付清 16,800 + 12,000 = 28,800）。
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")
	today := time.Now().Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"tingxie", "hegui"},
		EndDate:      endDate,
		FromTrial:    true,
		Payment:      billing.ActivationPayment{Mode: "paid", Amount: "28800", Date: today, Method: "对公转账"},
	}, env.adminID); err != nil {
		t.Fatalf("试用转正式失败: %v", err)
	}
	converted, err := env.svc.GetInstitution(ctx, institution.ID)
	if err != nil {
		t.Fatalf("读取转正后机构失败: %v", err)
	}
	if converted.Mode != billing.AccountModeFormal {
		t.Fatalf("转正后机构模式应为 formal，实际 %q", converted.Mode)
	}

	// D-6 回归场景：转正后再点「生成通知函」（前端还带着 trial 的旧请求），
	// 必须得到正式开通函，且金额/产品行按正式口径——绝不能再生成试用函。
	formal, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "trial"})
	if err != nil {
		t.Fatalf("转正后生成通知函失败: %v", err)
	}
	if formal.DocType != billing.DocTypeServiceConfirm || !strings.HasPrefix(formal.DocNo, fmt.Sprintf("LC-SV-%d-", year)) {
		t.Fatalf("转正后应生成正式开通函（LC-SV），实际 %+v", formal)
	}
	if formal.ID == first.ID {
		t.Fatalf("转正后的正式开通函不应复用试用函记录: %+v", formal)
	}
	formalPreview, err := documents.Preview(ctx, formal.ID, env.adminID)
	if err != nil {
		t.Fatalf("预览正式函失败: %v", err)
	}
	if formalPreview.Title != "服务开通确认函" || formalPreview.InfoSection != "服务信息" {
		t.Fatalf("正式函标题/信息盒不对: %+v", formalPreview)
	}
	assertLetterInfo(t, formalPreview, "服务费用", "¥ 28,800（已收讫）")
	assertLetterProduct(t, formalPreview, "听写病历", "6,000 人次接诊")
	assertLetterProduct(t, formalPreview, "合规卫士", "6,000 人次合规检查")

	// 转正后请求 kind=formal：同类型幂等返回同一份正式函。
	againFormal, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"})
	if err != nil {
		t.Fatalf("再次生成正式函失败: %v", err)
	}
	if againFormal.ID != formal.ID {
		t.Fatalf("正式函重复生成应返回同一份: %+v", againFormal)
	}

	// 列表：新→旧，试用一份 + 正式一份（同类型重复生成不新增记录）。
	list, err := documents.List(ctx, institution.ID, env.adminID)
	if err != nil {
		t.Fatalf("列出文档失败: %v", err)
	}
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("文档列表应有 2 条（试用 + 正式各一份），实际 %+v", list)
	}
	if list.Items[0].ID != formal.ID {
		t.Fatalf("列表应按生成时间倒序，首条应为最新: %+v", list.Items)
	}
	for _, item := range list.Items {
		if item.GeneratedAt == "" || item.FileSize <= 0 {
			t.Fatalf("列表字段不完整: %+v", item)
		}
	}

	// 下载：字节以 %PDF- 开头、大小与落库一致、单页。
	doc, err := documents.Download(ctx, first.ID, env.adminID)
	if err != nil {
		t.Fatalf("下载文档失败: %v", err)
	}
	if !bytes.HasPrefix(doc.Content, []byte("%PDF-")) {
		t.Fatalf("下载内容不是 PDF")
	}
	if int64(len(doc.Content)) != doc.FileSize || doc.FileSize != first.FileSize {
		t.Fatalf("PDF 大小不一致: len=%d file_size=%d first=%d", len(doc.Content), doc.FileSize, first.FileSize)
	}
	if pages := len(e2ePagePattern.FindAll(doc.Content, -1)); pages != 1 {
		t.Fatalf("PDF 页数 = %d, want 1", pages)
	}

	// 越权：另一个渠道（组织）的运营账号看不到该机构的文档，生成与下载都应 403。
	otherOrgID, otherAdminID := seedOtherOpsContext(env)
	if _, err := documents.Generate(ctx, institution.ID, otherAdminID, billing.GenerateDocumentRequest{Kind: "trial"}); !errors.Is(err, billing.ErrNoPermission) {
		t.Fatalf("越权生成应返回 ErrNoPermission，实际 %v", err)
	}
	if _, err := documents.Download(ctx, first.ID, otherAdminID); !errors.Is(err, billing.ErrNoPermission) {
		t.Fatalf("越权下载应返回 ErrNoPermission，实际 %v", err)
	}
	if _, err := documents.List(ctx, institution.ID, otherAdminID); !errors.Is(err, billing.ErrNoPermission) {
		t.Fatalf("越权列表应返回 ErrNoPermission，实际 %v", err)
	}
	_ = otherOrgID

	// 不存在的文档：404。
	if _, err := documents.Download(ctx, 99_999_999, env.adminID); !errors.Is(err, billing.ErrDocumentNotFound) {
		t.Fatalf("不存在的文档应返回 ErrDocumentNotFound，实际 %v", err)
	}
}

// seedOtherOpsContext 建一个与机构无关的渠道组织 + 运营账号（用于越权断言）。
func seedOtherOpsContext(env *billingTestEnv) (int64, int64) {
	env.t.Helper()
	var orgID int64
	if err := env.pool.QueryRow(env.ctx, `
INSERT INTO ops_organizations (name, type, status) VALUES ($1, 'agency', 'active') RETURNING id`,
		"越权渠道-"+env.suffix).Scan(&orgID); err != nil {
		env.t.Fatalf("创建越权渠道失败: %v", err)
	}
	env.channelIDs = append(env.channelIDs, orgID)
	var adminID int64
	phone := "17" + fmt.Sprintf("%09d", (time.Now().UnixNano()/1000)%1_000_000_000)
	if err := env.pool.QueryRow(env.ctx, `
INSERT INTO operations_admins (name, phone, username, password_hash, org_id, is_active, session_version, created_at, updated_at)
VALUES ($1, $2::varchar, $2::text, 'x', $3, 1, 1, NOW(), NOW())
RETURNING id`, "越权运营-"+env.suffix, phone, orgID).Scan(&adminID); err != nil {
		env.t.Fatalf("创建越权运营账号失败: %v", err)
	}
	env.salesIDs = append(env.salesIDs, adminID)
	return orgID, adminID
}
