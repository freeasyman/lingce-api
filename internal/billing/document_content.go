package billing

// 从机构档案数据组装通知函内容（纯函数，不查库）。
//
// 额度单位按产品说人话（2027 口径）：
//   人次成交分析 / 人次随访分析 / 人次合规检查 / 人次接诊 / 张图片 / 篇文章 / 条视频脚本；
//   客户总监（kehu 另案）仍按小时计费，它的 hour 文案保留。
// round / prompt 已整体删除：它们不再出现在任何通知函里（只有归档数据里还有）。
//
// 客户总监的小时必须写清「这些小时是什么录音」：客户看不懂「小时随访生成」，
// 但看得懂「400 小时接诊录音」。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	billingpdf "github.com/freeasyman/lingce-api/internal/billing/pdf"
)

// documentProductOrder 是内容表里的产品顺序（与设计稿一致）。
var documentProductOrder = []string{"yingke", "kehu", "suifang", "tingxie", "hegui", "huoke"}

// documentUnitOrder 是每个产品下额度单位的展示顺序（与价目表/设计稿一致）。
var documentUnitOrder = map[string][]string{
	"yingke":  {"person"},
	"kehu":    {"hour", "shot", "record", "person"},
	"suifang": {"person"},
	"tingxie": {"person"},
	"hegui":   {"person"},
	"huoke":   {"shot", "record", "video_script"},
}

// documentUnitLabels 是「产品 + 单位」对应的中文单位文案。
//
// 这是后端通知函的唯一单位文案表；前端对应表在
// packages/product-ui/src/quota-product-units.ts，两边的 hour 文案由
// document_unit_copy_test.go / quota-product-units.test.ts 锁定为同一组值。
var documentUnitLabels = map[string]map[string]string{
	"yingke":  {"person": "人次成交分析"},
	"kehu":    {"hour": "小时接诊录音", "shot": "张截图", "record": "次对话", "person": "人次"},
	"suifang": {"person": "人次随访分析"},
	"tingxie": {"person": "人次接诊"},
	"hegui":   {"person": "人次合规检查"},
	"huoke":   {"shot": "张图片", "record": "篇文章", "video_script": "条视频脚本"},
}

// documentUnitFallback 是产品不在上表时的兜底单位文案。
var documentUnitFallback = map[string]string{
	"hour": "小时", "record": "条", "shot": "张", "person": "人", "video_script": "条",
}

// documentProductFallbackNames 是 product_catalog 查不到时的产品名兜底。
var documentProductFallbackNames = map[string]string{
	"yingke": "赢客专家", "kehu": "客户总监", "suifang": "随访顾问",
	"tingxie": "听写病历", "hegui": "合规卫士", "huoke": "获客先锋",
}

// documentLetterInput 是组装通知函所需的全部输入。
type documentLetterInput struct {
	Institution  *Institution
	DocType      string
	DocNo        string
	Date         time.Time
	ProductNames map[string]string
	SalesName    string
	SalesPhone   string
	Company      string
	// FormalOrder 是最近一次正式订单（开通/续费）。正式函按这张单取产品与金额；
	// 找不到正式订单时为空，buildDocumentLetter 退回旧的全量口径。试用函忽略它。
	FormalOrder *Order
}

// documentProductCodesOfOrder 返回订单 items 里的产品编码（去重、排序稳定）。
func documentProductCodesOfOrder(order *Order) []string {
	if order == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(order.Items))
	codes := make([]string, 0, len(order.Items))
	for _, item := range order.Items {
		code := normalizeEnum(item.ProductCode)
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// documentProductCodes 返回机构已开通的产品编码（排序稳定）。
func documentProductCodes(products map[string]map[string]InstitutionQuota) []string {
	seen := make(map[string]struct{}, len(products))
	codes := make([]string, 0, len(products))
	for code := range products {
		normalized := normalizeEnum(code)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		codes = append(codes, normalized)
	}
	sort.Strings(codes)
	return codes
}

// orderedProductCodes 按设计稿顺序排列产品编码，未知产品排在最后。
func orderedProductCodes(codes []string) []string {
	known := make(map[string]struct{}, len(documentProductOrder))
	for _, code := range documentProductOrder {
		known[code] = struct{}{}
	}
	ordered := make([]string, 0, len(codes))
	for _, code := range documentProductOrder {
		for _, candidate := range codes {
			if candidate == code {
				ordered = append(ordered, code)
				break
			}
		}
	}
	extra := make([]string, 0, len(codes))
	for _, code := range codes {
		if _, ok := known[code]; !ok {
			extra = append(extra, code)
		}
	}
	sort.Strings(extra)
	return append(ordered, extra...)
}

// documentUnitLabel 返回某产品某单位的中文文案。
func documentUnitLabel(productCode, unit string) string {
	if labels, ok := documentUnitLabels[productCode]; ok {
		if label, ok := labels[unit]; ok {
			return label
		}
	}
	if label, ok := documentUnitFallback[unit]; ok {
		return label
	}
	return unit
}

// orderedUnits 返回某产品下要展示的额度单位：先按既定顺序，再补未列出的单位。
func orderedUnits(productCode string, quota map[string]InstitutionQuota) []string {
	units := make([]string, 0, len(quota))
	seen := make(map[string]struct{}, len(quota))
	for _, unit := range documentUnitOrder[productCode] {
		if _, ok := quota[unit]; ok {
			units = append(units, unit)
			seen[unit] = struct{}{}
		}
	}
	extra := make([]string, 0, len(quota))
	for unit := range quota {
		if _, ok := seen[unit]; !ok {
			extra = append(extra, unit)
		}
	}
	sort.Strings(extra)
	return append(units, extra...)
}

// documentProductRows 把机构额度组装成「产品 + 额度」表行。
//
// codes 是要展示的产品（正式函 = 最近一次正式订单 items 里的产品；无订单时 = 机构全部产品）。
// effectiveOn 非空时只保留 effective_from 不晚于该日期的额度行：续费时新勾选、
// effective_from 在未来才生效的产品当前还没有可用额度，不写进本期通知函。
func documentProductRows(institution *Institution, productNames map[string]string, codes []string, effectiveOn string) []billingpdf.ProductRow {
	codes = orderedProductCodes(codes)
	rows := make([]billingpdf.ProductRow, 0, len(codes))
	for _, code := range codes {
		quota := institution.Products[code]
		parts := make([]string, 0, 4)
		for _, unit := range orderedUnits(code, quota) {
			entry := quota[unit]
			if effectiveOn != "" && entry.EffectiveFrom != "" && entry.EffectiveFrom > effectiveOn {
				continue
			}
			cents, err := parseAmountCents(entry.Granted)
			if err != nil || cents <= 0 {
				continue
			}
			parts = append(parts, formatDocumentNumber(entry.Granted)+" "+documentUnitLabel(code, unit))
		}
		if len(parts) == 0 {
			continue
		}
		name := strings.TrimSpace(productNames[code])
		if name == "" {
			name = documentProductFallbackNames[code]
		}
		if name == "" {
			name = code
		}
		rows = append(rows, billingpdf.ProductRow{Name: name, Quota: strings.Join(parts, "　/　")})
	}
	return rows
}

// buildDocumentLetter 把机构数据组装成 PDF 渲染所需的纯数据 DTO。
func buildDocumentLetter(input documentLetterInput) (billingpdf.Letter, error) {
	institution := input.Institution
	if institution == nil {
		return billingpdf.Letter{}, invalidf("机构不存在")
	}
	trial := input.DocType == DocTypeTrialNotice

	periodStart := strings.TrimSpace(institution.Start)
	periodEnd := strings.TrimSpace(institution.End)
	if periodStart == "" || periodEnd == "" {
		return billingpdf.Letter{}, invalidf("机构服务期不完整，暂时无法生成通知函")
	}

	company := strings.TrimSpace(input.Company)
	if company == "" {
		company = DefaultDocumentCompany
	}

	order := input.FormalOrder
	if trial {
		order = nil
	}
	productCodes := documentProductCodes(institution.Products)
	effectiveOn := ""
	if order != nil {
		productCodes = documentProductCodesOfOrder(order)
		effectiveOn = formatDateOnly(input.Date)
	}
	rows := documentProductRows(institution, input.ProductNames, productCodes, effectiveOn)
	if len(rows) == 0 {
		// 正式函按最近开通/续费订单出函：订单产品为空、或这些产品本期都没有可展示额度
		//（未来才生效/已清零）时不出函。返回可识别业务错误，交给接口给销售明确提示。
		if !trial && order != nil {
			return billingpdf.Letter{}, fmt.Errorf("%w: 订单 %s 本期没有可展示的产品", ErrLetterNoProducts, order.OrderNo)
		}
		return billingpdf.Letter{}, invalidf("机构还没有可展示的产品额度，无法生成通知函")
	}

	periodLabel := "服务期限"
	feeLabel := "服务费用"
	infoSection := "服务信息"
	productSection := "服务内容"
	quotaHeader := "服务额度"
	if trial {
		periodLabel = "试用期限"
		feeLabel = "试用费用"
		infoSection = "试用信息"
		productSection = "试用内容"
		quotaHeader = "试用额度"
	}

	feeText, feeBold := documentFeeText(institution, trial, order)

	// 抬头：客户全称 + 联系人 + 职务，用全角空格分隔（职务为空时不额外留空格，也不加括号）。
	salutation := "尊敬的　" + documentCustomerName(institution) + "　"
	if contact := strings.TrimSpace(institution.Contact); contact != "" {
		salutation += contact
		if title := strings.TrimSpace(institution.Title); title != "" {
			salutation += "　" + title
		}
	}
	salutation += "："

	intro := "您好！感谢贵机构对灵策的信任与支持。我们已为贵机构开通以下正式服务，现将相关信息正式告知如下，敬请查阅。"
	if trial {
		intro = "您好！感谢贵机构对灵策的信任与支持。我们已为您开通以下产品的试用服务，试用期间不收取任何费用。现将相关信息正式告知如下，敬请查阅。"
	}

	tips := []string{
		"服务额度使用完后，可随时联系您的专属顾问增购增量包。",
		"服务到期前我们会提前提醒您续期，服务期内产生的数据均可随时查看。",
	}
	if trial {
		tips = []string{
			"试用期至 " + formatDocumentDate(periodEnd) + "，试用额度有限，请合理安排使用。",
			"试用期内贵机构产生的数据在试用结束后仍会保留；试用到期后服务自动停止，如需继续使用，请联系您的专属顾问。",
		}
	}

	startItems := []string{"打开浏览器访问　**https://portal.khgl.xyz**"}
	if adminPhone := documentAdminPhone(institution); adminPhone != "" {
		startItems = append(startItems, "使用管理员手机号 **"+formatDocumentPhone(adminPhone, " ")+
			"** 登录；初始密码由您的专属顾问单独告知，首次登录后请及时修改")
	} else {
		startItems = append(startItems, "使用管理员账号登录；初始密码由您的专属顾问单独告知，首次登录后请及时修改")
	}

	advisorName := strings.TrimSpace(input.SalesName)
	if advisorName == "" {
		advisorName = strings.TrimSpace(institution.Sales)
	}
	isBrandAdvisor := false
	if advisorName == "" {
		// 没有具体员工顾问：名字用「灵策顾问」，头像改用灵策品牌标记。
		advisorName = "灵策顾问"
		isBrandAdvisor = true
	}

	dateText := input.Date.Format("2006-01-02")
	periodText := formatDocumentDate(periodStart) + "　至　" + formatDocumentDate(periodEnd)
	if days := documentPeriodDays(periodStart, periodEnd); days > 0 {
		periodText += "（共 " + strconv.Itoa(days) + " 天）"
	}

	return billingpdf.Letter{
		DocNo:          input.DocNo,
		DocDate:        dateText,
		Title:          documentTitleOf(input.DocType),
		Salutation:     salutation,
		Intro:          intro,
		InfoSection:    infoSection,
		InfoRows:       []billingpdf.InfoRow{{Label: periodLabel, Value: periodText}, {Label: feeLabel, Value: feeText, ValueBold: feeBold}},
		ProductSection: productSection,
		QuotaHeader:    quotaHeader,
		Products:       rows,
		StartSection:   "开始使用",
		StartItems:     startItems,
		TipSection:     "温馨提示",
		TipItems:       tips,
		Advisor:        billingpdf.Advisor{Name: advisorName, Phone: formatDocumentPhone(input.SalesPhone, "-"), IsBrand: isBrandAdvisor},
		AdvisorSection: "您的专属顾问",
		Company:        company,
		SignDate:       formatDocumentDate(dateText),
		FooterLeft:     company,
		FooterRight:    documentFooterNote,
		// 统一使用实拍公章：盖在公司名中间偏左、带轻微旋转。
		RealSeal:        true,
		SealOverCompany: true,
	}, nil
}

// institutionDocumentOf 把存储行映射成机构档案里的文档记录。
func institutionDocumentOf(doc Document) InstitutionDocument {
	return InstitutionDocument{
		ID:          doc.ID,
		No:          doc.DocNo,
		Kind:        documentKindOf(doc.DocType),
		DocType:     doc.DocType,
		At:          doc.GeneratedAt.Format("2006-01-02 15:04"),
		GeneratedAt: doc.GeneratedAt.Format(time.RFC3339),
		By:          doc.GeneratedByName,
		FileSize:    doc.FileSize,
	}
}
