package billing

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"time"
)

// 流水 CSV 导出的约定（F2）：
//
//   - 一次最多导出 MaxLedgerExportRows 行，超过返回 400 并要求收窄时间范围，
//     避免运营误点导出把整张流水表拉进内存、也避免前端等到超时；
//   - 文件用 UTF-8 BOM 开头 + encoding/csv 生成，Excel 直接双击打开中文不乱码，
//     reason 里的逗号/引号/换行由 encoding/csv 负责加引号转义。
const (
	// MaxLedgerExportRows 是单次导出的行数上限。
	MaxLedgerExportRows = 100000

	// ledgerCSVTimeLayout 是 created_at 的输出格式：可排序、Excel 能识别成时间，
	// 统一按 UTC 输出，避免同一份流水在不同时区导出时时间列不一致。
	ledgerCSVTimeLayout = "2006-01-02 15:04:05"

	// csvUTF8BOM 让 Excel 把文件识别成 UTF-8（没有 BOM 时中文列会乱码）。
	csvUTF8BOM = "\xef\xbb\xbf"
)

// ledgerCSVHeader 是导出 CSV 的表头，顺序即列顺序（财务/运维按列名对账）。
var ledgerCSVHeader = []string{
	"tenant_id",
	"product_code",
	"product_name",
	"unit",
	"unit_label",
	"unit_generation",
	"type",
	"amount",
	"source",
	"reason",
	"linked_order_id",
	"operator",
	"created_at",
}

// LedgerExportRow 是导出的一行流水：流水字段 + 价目表里的产品名（流水表本身不存产品名）。
type LedgerExportRow struct {
	TenantID    int64
	ProductCode string
	ProductName string
	Unit        string
	// UnitLabel 是「产品 + 单位」的人话文案（导出时按产品补，流水表只存单位键）。
	UnitLabel string
	// UnitGeneration 是单位代际：legacy（hour / round / prompt 与旧口径单位）/
	// current（2027 新单位）。财务按 (product, unit, generation) 汇总，hour 与 person 不可相加。
	UnitGeneration string
	Type           string
	Amount         Decimal
	Source         string
	Reason         string
	LinkedOrderID  *int64
	Operator       string
	CreatedAt      time.Time
}

// LedgerExport 是导出结果：下载文件名 + 待写出的行。
//
// 文件名与行分开返回，handler 可以先把 Content-Disposition 写好再流式写 CSV，
// 单测也能直接断言文件名规则而不必解析 HTTP 头。
type LedgerExport struct {
	Filename string
	Rows     []LedgerExportRow
}

// ExportLedger 导出额度流水（F2）。
//
// 过滤参数校验与分页查询共用 normalizeLedgerFilters，导出只是不分页；
// 一次性取 MaxLedgerExportRows+1 行来判断是否超限（多取的那一行只用于报错）。
func (s *Service) ExportLedger(ctx context.Context, query LedgerQuery) (*LedgerExport, error) {
	query, err := normalizeLedgerFilters(query)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ListLedgerForExport(ctx, query, MaxLedgerExportRows+1)
	if err != nil {
		return nil, fmt.Errorf("export ledger: %w", err)
	}
	if len(rows) > MaxLedgerExportRows {
		return nil, invalidf("导出结果超过 %d 行上限，请收窄 from/to 时间范围，或补充 product/unit 过滤后重试",
			MaxLedgerExportRows)
	}
	if rows == nil {
		rows = []LedgerExportRow{}
	}
	// 单位文案与代际在导出时补：流水表只存 unit 键，产品维度只在导出这一层展开，
	// 不要求每次扣量都把文案写进流水（历史行也能立刻拿到正确标签）。
	for index := range rows {
		rows[index].UnitLabel = ledgerUnitLabel(rows[index].ProductCode, rows[index].Unit)
		rows[index].UnitGeneration = unitGenerationOf(rows[index].ProductCode, rows[index].Unit)
	}
	return &LedgerExport{
		Filename: fmt.Sprintf("entitlement-ledger-%d-%s.csv", query.TenantID, s.clock().Format("20060102")),
		Rows:     rows,
	}, nil
}

// writeLedgerCSV 把导出结果写成 UTF-8 BOM + CSV 文本。
//
// 先写 BOM 再写表头，保证 Excel 用 UTF-8 打开；字段转义交给 encoding/csv，
// 因此 reason 里出现逗号、双引号、换行都能被正确还原。
func writeLedgerCSV(w io.Writer, rows []LedgerExportRow) error {
	if _, err := io.WriteString(w, csvUTF8BOM); err != nil {
		return fmt.Errorf("write csv bom: %w", err)
	}
	writer := csv.NewWriter(w)
	if err := writer.Write(ledgerCSVHeader); err != nil {
		return fmt.Errorf("write csv header: %w", err)
	}

	record := make([]string, len(ledgerCSVHeader))
	for _, row := range rows {
		record[0] = strconv.FormatInt(row.TenantID, 10)
		record[1] = row.ProductCode
		record[2] = row.ProductName
		record[3] = row.Unit
		record[4] = row.UnitLabel
		record[5] = row.UnitGeneration
		record[6] = row.Type
		record[7] = row.Amount.String()
		record[8] = row.Source
		record[9] = row.Reason
		record[10] = ""
		if row.LinkedOrderID != nil {
			record[10] = strconv.FormatInt(*row.LinkedOrderID, 10)
		}
		record[11] = row.Operator
		record[12] = row.CreatedAt.UTC().Format(ledgerCSVTimeLayout)
		if err := writer.Write(record); err != nil {
			return fmt.Errorf("write csv row: %w", err)
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return fmt.Errorf("flush csv: %w", err)
	}
	return nil
}

// 单位代际（C13）。用「产品当前单位表 + 单位键」判定，不使用流水时间：
//   - 产品有登记（documentUnitOrder）时，登记内的单位是 current，登记外的是 legacy
//     （例如听写旧的 record 份数、获客折算后残留的 person 死额度）；
//   - 产品未登记时，退休单位（hour/round/prompt）为 legacy，新单位为 current。
//
// 注意：客户总监（kehu）的 hour 仍在其产品单位表里，因此标 current——它还是
// 在售口径，不是「历史只读」。hour 与 person 不可相加的口径由 unit_generation
// 与 product_code 两列共同保证。
func unitGenerationOf(productCode, unit string) string {
	productCode = normalizeEnum(productCode)
	unit = normalizeEnum(unit)
	if units, ok := documentUnitOrder[productCode]; ok {
		for _, current := range units {
			if normalizeEnum(current) == unit {
				return "current"
			}
		}
		return "legacy"
	}
	switch unit {
	case UnitHour, "round", "prompt":
		return "legacy"
	default:
		return "current"
	}
}

// ledgerLegacyUnitLabels 是历史单位在台账里的兜底文案（退出定价的单位不再进
// documentUnitLabels，但导出必须让人看得懂旧行）。
var ledgerLegacyUnitLabels = map[string]string{
	"hour":   "小时",
	"person": "人次",
	"record": "份/篇（旧口径）",
	"round":  "轮（旧口径）",
	"prompt": "题次（旧口径）",
}

// ledgerUnitLabel 返回台账里的单位人话文案：current 单位用产品专属文案，
// legacy 单位用历史兜底文案（避免把旧 `record=份病历` 写成 `篇文章`）。
func ledgerUnitLabel(productCode, unit string) string {
	unit = normalizeEnum(unit)
	if unitGenerationOf(productCode, unit) == "legacy" {
		if label, ok := ledgerLegacyUnitLabels[unit]; ok {
			return label
		}
	}
	return documentUnitLabel(normalizeEnum(productCode), unit)
}
