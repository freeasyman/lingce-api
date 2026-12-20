package opsdashboard

type Overview struct {
	Range       string `json:"range"`
	StartDate   string `json:"start_date"`
	EndDate     string `json:"end_date"`
	GeneratedAt string `json:"generated_at"`

	KPIs         KPIs               `json:"kpis"`
	Previous     *KPIs              `json:"previous,omitempty"`
	Terminals    []TerminalSummary  `json:"terminals"`
	Sources      []SourceSummary    `json:"recording_sources"`
	LoginTrend   []LoginTrendPoint  `json:"login_trend"`
	RecTrend     []RecTrendPoint    `json:"recording_trend"`
	CostTrend    []CostTrendPoint   `json:"cost_trend"`
	Cost         CostSummary        `json:"cost"`
	Products     []ProductSummary   `json:"products"`
	Rankings     []ProductRanking   `json:"institution_rankings"`
	Institutions InstitutionSummary `json:"institutions"`
}

type KPIs struct {
	LoginPeople        int     `json:"login_people"`
	LoginEvents        int     `json:"login_events"`
	LoginTenants       int     `json:"login_tenants"`
	RecordingTerminals int     `json:"recording_terminals"`
	OnlineHardware     int     `json:"online_hardware"`
	Recordings         int     `json:"recordings"`
	RecordingTenants   int     `json:"recording_tenants"`
	ProductUsageCount  int     `json:"product_usage_count"`
	ProductsWithUsage  int     `json:"products_with_usage"`
	AICost             float64 `json:"ai_cost"`
	AICalls            int     `json:"ai_calls"`
}

type TerminalSummary struct {
	Type  string `json:"type"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type SourceSummary struct {
	Source string `json:"source"`
	Label  string `json:"label"`
	Count  int    `json:"count"`
}

type LoginTrendPoint struct {
	Date    string `json:"date"`
	People  int    `json:"people"`
	Events  int    `json:"events"`
	Tenants int    `json:"tenants"`
}

type RecTrendPoint struct {
	Date       string `json:"date"`
	Recordings int    `json:"recordings"`
	Tenants    int    `json:"tenants"`
}

type CostTrendPoint struct {
	Date  string  `json:"date"`
	Calls int     `json:"calls"`
	Cost  float64 `json:"cost"`
}

type CostSummary struct {
	Total      float64           `json:"total"`
	Calls      int               `json:"calls"`
	ByProduct  []CostProductRow  `json:"by_product"`
	ByFunction []CostFunctionRow `json:"by_function"`
	TopTenants []CostTenantRow   `json:"top_tenants"`
}

type CostProductRow struct {
	ProductCode string  `json:"product_code"`
	ProductName string  `json:"product_name"`
	Category    string  `json:"category"`
	Calls       int     `json:"calls"`
	Cost        float64 `json:"cost"`
}

type CostFunctionRow struct {
	ProductCode  string  `json:"product_code"`
	ProductName  string  `json:"product_name"`
	Category     string  `json:"category"`
	FunctionKey  string  `json:"function_key"`
	FunctionName string  `json:"function_name"`
	Calls        int     `json:"calls"`
	Cost         float64 `json:"cost"`
}

type CostTenantRow struct {
	TenantID   int64   `json:"tenant_id"`
	TenantName string  `json:"tenant_name"`
	Calls      int     `json:"calls"`
	Cost       float64 `json:"cost"`
}

type ProductSummary struct {
	ProductCode string        `json:"product_code"`
	ProductName string        `json:"product_name"`
	Units       []UnitSummary `json:"units"`
}

type UnitSummary struct {
	Unit        string  `json:"unit"`
	Label       string  `json:"label"`
	Used        float64 `json:"used"`
	Balance     float64 `json:"balance"`
	Granted     float64 `json:"granted"`
	Tenants     int     `json:"tenants"`
	UsedTenants int     `json:"used_tenants"`
	Legacy      bool    `json:"legacy"`
}

type ProductRanking struct {
	ProductCode string        `json:"product_code"`
	ProductName string        `json:"product_name"`
	Unit        string        `json:"unit"`
	UnitLabel   string        `json:"unit_label"`
	Legacy      bool          `json:"legacy"`
	Top         []TenantUsage `json:"top"`
	Bottom      []TenantUsage `json:"bottom"`
}

type TenantUsage struct {
	TenantID   int64   `json:"tenant_id"`
	TenantName string  `json:"tenant_name"`
	Used       float64 `json:"used"`
}

type InstitutionSummary struct {
	Total      int            `json:"total"`
	NewCount   int            `json:"new_count"`
	NewTrial   int            `json:"new_trial"`
	NewFormal  int            `json:"new_formal"`
	Expiring7d int            `json:"expiring_7d"`
	Statuses   map[string]int `json:"statuses"`
}

// Cost labels are kept in one place so the business dictionary can be reviewed
// and corrected without touching the aggregation queries.
type costLabel struct {
	ProductCode  string
	ProductName  string
	Category     string
	FunctionKey  string
	FunctionName string
}

var productNames = map[string]string{
	"huoke":   "获客先锋",
	"yingke":  "赢客专家",
	"kehu":    "客户总监",
	"suifang": "随访顾问",
	"tingxie": "听写病历",
	"hegui":   "合规卫士",
}

var unitLabels = map[string]string{
	"person":       "人次",
	"shot":         "张图片",
	"record":       "篇文章",
	"video_script": "条视频脚本",
	"hour":         "小时",
	"round":        "轮",
	"prompt":       "题次",
}

var recordingSourceLabels = map[string]string{
	"smart_badge": "智能工牌",
	"badge":       "智能工牌",
	"watch":       "智能手表",
	"smart_watch": "智能手表",
	"desktop":     "桌面端录音器",
	"desktop_app": "桌面端录音器",
	"manual":      "手动上传",
	"mobile_app":  "移动端",
	"realtime":    "实时录音",
	"mic":         "麦克风",
}
