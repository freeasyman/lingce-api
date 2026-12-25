package billing

// 运营端「开通通知函 / 服务开通确认函」的生成、列表与下载。
//
// 生成流程：数据权限校验 → 机构必须已开通 → 取机构档案/额度/应收/归属销售 →
// 组装纯数据 DTO → 纯 Go 渲染 A4 单页 PDF → 编号与 PDF 字节一起落库。
// 每次生成都是一条新记录（旧记录保留），客户拿旧函来核对时能重新下载当初那一版。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	billingpdf "github.com/freeasyman/lingce-api/internal/billing/pdf"
)

// documentNoMaxAttempts 是编号撞号时的重试次数（并发生成同一前缀的概率极低）。
const documentNoMaxAttempts = 5

// DocumentService 是通知函文档的服务入口。
type DocumentService struct {
	institutions *InstitutionService
	store        *Store
	now          func() time.Time
	company      string
}

// NewDocumentService 装配文档服务；权限校验复用机构服务的同一套数据权限。
func NewDocumentService(institutions *InstitutionService, store *Store) *DocumentService {
	return &DocumentService{
		institutions: institutions,
		store:        store,
		now:          time.Now,
		company:      DefaultDocumentCompany,
	}
}

// clock 返回可替换的当前时间（单测固定时间）。
func (s *DocumentService) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// Generate 生成一份通知函并留档。
//
// 函类型以机构当前状态决定（D-6）：kind 仍要做格式校验（非法值 400），但不再作为
// 函类型的唯一依据——试用期内的机构出试用函；已转正的机构出正式开通函（金额/产品行
// 按正式口径）。这样转正后即使前端还带着 trial 的旧请求，也不会再生出一份「用正式
// 数据填充的试用函」。
func (s *DocumentService) Generate(ctx context.Context, tenantID, adminID int64, req GenerateDocumentRequest) (*DocumentItem, error) {
	if _, err := documentTypeOfKind(req.Kind); err != nil {
		return nil, err
	}
	return s.generate(ctx, tenantID, adminID, false)
}

// GenerateForRenewal 在续费成功后生成一份新的正式通知函。
//
// 与 Generate 共用同一套生成逻辑，但跳过「同机构同类型已存在就复用」的幂等：
// 续费对应一张新订单，应多留一份新函（编号递增），客户拿旧函核对时仍能下载当初那一版。
//
// 若本次续费订单没有本期可展示的产品（例如全换成下期才生效的新产品），这是正常业务
// 状态而不是失败：跳过自动出函并记日志，不影响已经提交的续费事务。
func (s *DocumentService) GenerateForRenewal(ctx context.Context, tenantID, adminID int64) (*DocumentItem, error) {
	item, err := s.generate(ctx, tenantID, adminID, true)
	if errors.Is(err, ErrLetterNoProducts) {
		slog.Warn("skip notice letter after renewal: no displayable products in current period",
			"tenant_id", tenantID, "error", err)
		return nil, nil
	}
	return item, err
}

// generate 是 Generate / GenerateForRenewal 的共同实现。
//
// forceNew=false：同机构同类型已有函时复用（一次开通只对应一份函）；
// forceNew=true：无论如何都落一条新记录（续费）。
func (s *DocumentService) generate(ctx context.Context, tenantID, adminID int64, forceNew bool) (*DocumentItem, error) {
	// 数据权限最先校验：幂等命中直接返回已有函的路径也不能绕过权限，
	// 否则别的渠道账号可以通过「生成」探到其它机构的文档记录。
	if err := s.institutions.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}

	// 机构当前状态决定函类型（D-6）；未开通的机构由 buildLetter 报 400。
	institution, err := s.institutions.GetInstitutionForAdmin(ctx, tenantID, adminID)
	if err != nil {
		return nil, err
	}
	docType := documentTypeForInstitution(institution)

	// 幂等：一次开通只对应一份函。同机构同类型已生成过 → 直接返回已有的那份。
	if !forceNew {
		existingDocs, err := s.store.ListDocumentsByTenant(ctx, tenantID)
		if err != nil {
			return nil, fmt.Errorf("查询已有通知函失败: %w", err)
		}
		for index := range existingDocs {
			if normalizeEnum(existingDocs[index].DocType) == docType {
				// 正式函即使已有存档，只要最近开通/续费订单本期没有可展示产品，也返回业务
				// 错误而不是让「生成」看起来成功；旧函仍可下载，但不应被当成当前有效函。
				if docType == DocTypeServiceConfirm {
					if _, err := s.buildLetter(ctx, tenantID, adminID, docType, existingDocs[index].DocNo, s.clock()); errors.Is(err, ErrLetterNoProducts) {
						return nil, err
					}
				}
				item := documentItemOf(existingDocs[index])
				return &item, nil
			}
		}
	}

	generatedByName, err := s.store.GetOperatorName(ctx, adminID)
	if err != nil || strings.TrimSpace(generatedByName) == "" {
		// 操作人名字取不到不影响文档本身，退回账号 id（前端显示 admin#123）。
		generatedByName = fmt.Sprintf("admin#%d", adminID)
	}

	now := s.clock()
	prefix := documentNoPrefix(docType, now.Year())
	for attempt := 0; attempt < documentNoMaxAttempts; attempt++ {
		existing, err := s.store.ListDocumentNumbers(ctx, prefix)
		if err != nil {
			return nil, err
		}
		docNo := nextDocumentNo(prefix, existing)

		content, err := s.renderLetter(ctx, tenantID, adminID, docType, docNo, now)
		if err != nil {
			return nil, err
		}

		doc, err := s.store.InsertDocument(ctx, InsertDocumentInput{
			TenantID:    tenantID,
			DocType:     docType,
			DocNo:       docNo,
			GeneratedAt: now,
			GeneratedBy: adminID,
			FileSize:    int64(len(content)),
			Content:     content,
		})
		if errors.Is(err, ErrDocumentNoExists) {
			continue
		}
		if err != nil {
			return nil, err
		}
		doc.GeneratedByName = generatedByName
		item := documentItemOf(doc)
		return &item, nil
	}
	return nil, fmt.Errorf("billing: 文档编号连续冲突，请稍后重试")
}

// buildLetter 按当前机构数据（机构信息、产品、销售归属）组装通知函内容 DTO。
// 生成 PDF、重排、前端预览三处共用同一份数据，保证内容永远一致。
func (s *DocumentService) buildLetter(ctx context.Context, tenantID, adminID int64, docType, docNo string, now time.Time) (billingpdf.Letter, error) {
	institution, err := s.institutions.GetInstitutionForAdmin(ctx, tenantID, adminID)
	if err != nil {
		return billingpdf.Letter{}, err
	}
	if !institution.Open {
		return billingpdf.Letter{}, invalidf("机构尚未开通，无法生成通知函")
	}

	// 正式函按「最近一次正式订单」取产品与金额；试用函保持原有全量口径。
	// 找不到正式订单（存量机构、只有赠量/试用单等）时退回旧的全量口径。
	var formalOrder *Order
	if docType != DocTypeTrialNotice {
		latest, err := s.store.GetLatestFormalOrder(ctx, tenantID)
		switch {
		case err == nil:
			formalOrder = &latest
		case errors.Is(err, ErrOrderNotFound):
			formalOrder = nil
		default:
			return billingpdf.Letter{}, err
		}
	}
	productCodes := documentProductCodes(institution.Products)
	if formalOrder != nil {
		productCodes = documentProductCodesOfOrder(formalOrder)
	}
	productNames, err := s.store.ListProductNames(ctx, productCodes)
	if err != nil {
		return billingpdf.Letter{}, err
	}
	salesName, salesPhone, err := s.store.GetTenantSalesPhone(ctx, tenantID)
	if err != nil {
		return billingpdf.Letter{}, err
	}

	return buildDocumentLetter(documentLetterInput{
		Institution:  institution,
		DocType:      docType,
		DocNo:        docNo,
		Date:         now,
		ProductNames: productNames,
		SalesName:    salesName,
		SalesPhone:   salesPhone,
		Company:      s.company,
		FormalOrder:  formalOrder,
	})
}

// renderLetter 渲染一份通知函 PDF。
func (s *DocumentService) renderLetter(ctx context.Context, tenantID, adminID int64, docType, docNo string, now time.Time) ([]byte, error) {
	letter, err := s.buildLetter(ctx, tenantID, adminID, docType, docNo, now)
	if err != nil {
		return nil, err
	}
	content, err := billingpdf.Render(letter)
	if err != nil {
		return nil, fmt.Errorf("渲染通知函失败: %w", err)
	}
	return content, nil
}

// Preview 返回一份通知函的结构化内容，供前端直接排版预览（不解析 PDF）。
func (s *DocumentService) Preview(ctx context.Context, docID, adminID int64) (*billingpdf.Letter, error) {
	doc, err := s.store.GetDocument(ctx, docID)
	if err != nil {
		return nil, err
	}
	if err := s.institutions.requireTenantAccess(ctx, doc.TenantID, adminID); err != nil {
		return nil, err
	}
	letter, err := s.buildLetter(ctx, doc.TenantID, adminID, doc.DocType, doc.DocNo, doc.GeneratedAt)
	if err != nil {
		return nil, err
	}
	return &letter, nil
}

// RegenerateForTenant 用当前数据（机构信息、产品、销售归属）重排该机构已生成的通知函。
//
// 用途：归属（销售）变更后让函自动更新。只更新已存在的函；没有函时什么也不做，
// 避免在客户还没有开通过时凭空生成一封「通知函」。
// D-6：机构已转正后，存档的试用函不再用当前（正式）数据重排——试用函只在试用期内
// 有效，保留其试用期生成时的原样；其余函照常重排。
func (s *DocumentService) RegenerateForTenant(ctx context.Context, tenantID, adminID int64) (int, error) {
	docs, err := s.store.ListDocumentsByTenant(ctx, tenantID)
	if err != nil {
		return 0, fmt.Errorf("查询已有通知函失败: %w", err)
	}
	institution, err := s.institutions.GetInstitutionForAdmin(ctx, tenantID, adminID)
	if err != nil {
		return 0, err
	}
	currentType := documentTypeForInstitution(institution)
	now := s.clock()
	updated := 0
	for index := range docs {
		doc := docs[index]
		// D-6：转正后不再把正式数据写进存档的试用函。
		if normalizeEnum(doc.DocType) == DocTypeTrialNotice && currentType == DocTypeServiceConfirm {
			continue
		}
		content, err := s.renderLetter(ctx, tenantID, adminID, doc.DocType, doc.DocNo, now)
		if err != nil {
			return updated, err
		}
		if err := s.store.UpdateDocumentContent(ctx, doc.ID, content, adminID, now); err != nil {
			return updated, err
		}
		updated++
	}
	return updated, nil
}

// List 返回机构下的全部通知函记录（新→旧）。
func (s *DocumentService) List(ctx context.Context, tenantID, adminID int64) (*DocumentListResult, error) {
	if err := s.institutions.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	documents, err := s.store.ListDocumentsByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	items := make([]DocumentItem, 0, len(documents))
	for _, doc := range documents {
		items = append(items, documentItemOf(doc))
	}
	return &DocumentListResult{Items: items, Total: int64(len(items)), IsMock: false}, nil
}

// Download 读取一份通知函的 PDF 字节，并校验运营账号对所属机构的数据权限。
func (s *DocumentService) Download(ctx context.Context, docID, adminID int64) (*Document, error) {
	doc, err := s.store.GetDocument(ctx, docID)
	if err != nil {
		return nil, err
	}
	if err := s.institutions.requireTenantAccess(ctx, doc.TenantID, adminID); err != nil {
		return nil, err
	}
	return &doc, nil
}

// documentFileName 返回下载文件名（含扩展名）。
// 文件名带机构名：销售下载后不用打开文件就知道这封函是给哪个机构的。
func documentFileName(doc *Document, tenantName string) string {
	if name := strings.TrimSpace(tenantName); name != "" {
		return documentTitleOf(doc.DocType) + "-" + name + "-" + doc.DocNo + ".pdf"
	}
	return documentFileBaseName(doc.DocType, doc.DocNo) + ".pdf"
}

// TenantName 返回机构名（下载文件名用）。
func (s *DocumentService) TenantName(ctx context.Context, tenantID int64) (string, error) {
	return s.store.GetTenantName(ctx, tenantID)
}

// documentFallbackFileName 返回 ASCII 兜底文件名（老浏览器不支持 filename* 时使用）。
func documentFallbackFileName(doc *Document) string {
	return strings.TrimSpace(doc.DocNo) + ".pdf"
}
