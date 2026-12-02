package institutionreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store 报告数据访问。
type Store struct {
	pool *pgxpool.Pool
}

// NewStore 创建 Store。
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const reportColumns = `id, tenant_id, period_from, period_to, status, prompt_version, template_version,
 model_code, content::text, qa::text, data_snapshot::text, cover::text, version, selected_insights::text, selected_compliance::text, selected_followup::text, advisor_employee_id, generated_by,
 reviewed_by, reviewed_at, document_id, error_message, trace_id, created_at, updated_at`

func scanReport(row pgx.Row) (*Report, error) {
	var r Report
	err := row.Scan(&r.ID, &r.TenantID, &r.PeriodFrom, &r.PeriodTo, &r.Status, &r.PromptVersion,
		&r.TemplateVersion, &r.ModelCode, &r.Content, &r.QA, &r.DataSnapshot, &r.Cover, &r.Version, &r.SelectedInsights, &r.SelectedCompliance, &r.SelectedFollowup, &r.AdvisorEmployee,
		&r.GeneratedBy, &r.ReviewedBy, &r.ReviewedAt, &r.DocumentID, &r.ErrorMessage, &r.TraceID,
		&r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Create 创建报告。
func (s *Store) Create(ctx context.Context, in CreateInput) (*Report, error) {
	tpl := strings.TrimSpace(in.TemplateVersion)
	if tpl == "" {
		tpl = "v1"
	}
	ver, _ := s.NextVersion(ctx, in.TenantID, in.PeriodFrom, in.PeriodTo)
	row := s.pool.QueryRow(ctx, `INSERT INTO institution_reports
		(tenant_id, period_from, period_to, status, template_version, version, advisor_employee_id, generated_by)
		VALUES ($1,$2::date,$3::date,'draft',$4,$5,$6,$7) RETURNING `+reportColumns,
		in.TenantID, in.PeriodFrom, in.PeriodTo, tpl, ver, in.AdvisorEmployeeID, in.GeneratedBy)
	return scanReport(row)
}

// Get 读取单份报告（按租户隔离）。
func (s *Store) Get(ctx context.Context, tenantID, id int64) (*Report, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+reportColumns+` FROM institution_reports WHERE id=$1 AND tenant_id=$2`, id, tenantID)
	r, err := scanReport(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// List 列表。
func (s *Store) List(ctx context.Context, tenantID int64, status string, limit int) ([]*Report, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+reportColumns+` FROM institution_reports
		WHERE tenant_id=$1 AND ($2='' OR status=$2) ORDER BY created_at DESC LIMIT $3`, tenantID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*Report, 0, limit)
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		r.Content, r.QA, r.DataSnapshot = "", "", ""
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetStatus 更新状态。
func (s *Store) SetStatus(ctx context.Context, id int64, status, errMsg string) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET status=$2, error_message=$3, updated_at=now() WHERE id=$1`,
		id, status, errMsg)
	return err
}

// SetMeta 记录生成元信息。
func (s *Store) SetMeta(ctx context.Context, id int64, promptVersion, modelCode, traceID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports
		SET prompt_version=$2, model_code=$3, trace_id=$4, updated_at=now() WHERE id=$1`, id, promptVersion, modelCode, traceID)
	return err
}

// SetChapter 保存章节 markdown。
func (s *Store) SetChapter(ctx context.Context, id int64, chapter, md string) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports
		SET content = content || jsonb_build_object($2::text, $3::text), updated_at=now() WHERE id=$1`, id, chapter, md)
	return err
}

// SetQA 保存质检结果。
func (s *Store) SetQA(ctx context.Context, id int64, qa []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET qa=$2::jsonb, updated_at=now() WHERE id=$1`, id, string(qa))
	return err
}

// SetSnapshot 保存数据快照（基础指标）。
func (s *Store) SetSnapshot(ctx context.Context, id int64, snap []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET data_snapshot=$2::jsonb, updated_at=now() WHERE id=$1`, id, string(snap))
	return err
}

// Approve 定稿（锁正文）。
func (s *Store) Approve(ctx context.Context, id, reviewer int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports
		SET status='approved', reviewed_by=$2, reviewed_at=now(), updated_at=now() WHERE id=$1 AND status IN ('awaiting_review','approved','rendered')`,
		id, reviewer)
	return err
}

// SetDocument 绑定 PDF 文档。
func (s *Store) SetDocument(ctx context.Context, id, docID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET document_id=$2, status='rendered', updated_at=now() WHERE id=$1`, id, docID)
	return err
}

// AddRevision 记录一次正文修改。
func (s *Store) AddRevision(ctx context.Context, reportID int64, chapter, md string, editedBy *int64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO institution_report_revisions (report_id, chapter, content_md, edited_by)
		VALUES ($1,$2,$3,$4)`, reportID, chapter, md, editedBy)
	return err
}

// SaveEditedChapter 保存人工编辑并留痕。
func (s *Store) SaveEditedChapter(ctx context.Context, reportID int64, chapter, md string, editedBy *int64) error {
	if err := s.SetChapter(ctx, reportID, chapter, md); err != nil {
		return err
	}
	return s.AddRevision(ctx, reportID, chapter, md, editedBy)
}

// InsertJob 记一条章节任务。
func (s *Store) InsertJob(ctx context.Context, reportID int64, chapter string, round int, promptCode, promptVersion string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO institution_report_jobs (report_id, chapter, round, status, prompt_code, prompt_version, started_at)
		VALUES ($1,$2,$3,'running',$4,$5,now())`, reportID, chapter, round, promptCode, promptVersion)
	return err
}

// FinishJob 结束一条章节任务。
func (s *Store) FinishJob(ctx context.Context, reportID int64, chapter string, ok bool, errMsg string) error {
	status := "done"
	if !ok {
		status = "failed"
	}
	_, err := s.pool.Exec(ctx, `UPDATE institution_report_jobs SET status=$3, error_message=$4, finished_at=now()
		WHERE id = (SELECT id FROM institution_report_jobs WHERE report_id=$1 AND chapter=$2 ORDER BY id DESC LIMIT 1)`,
		reportID, chapter, status, errMsg)
	return err
}

// Prompt 提示词（recording_analysis_prompts 的激活版本）。
type Prompt struct {
	Code     string
	Version  string
	System   string
	Template string
}

// LoadPrompt 取激活版本提示词。
func (s *Store) LoadPrompt(ctx context.Context, code string) (*Prompt, error) {
	var p Prompt
	err := s.pool.QueryRow(ctx, `SELECT code, version, system_prompt, user_prompt_template
		FROM recording_analysis_prompts WHERE code=$1 AND is_active ORDER BY updated_at DESC LIMIT 1`, code).
		Scan(&p.Code, &p.Version, &p.System, &p.Template)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPromptNotFound
	}
	return &p, err
}

// InsertDocument 把 PDF 存进 tenant_documents（复用通函留档机制）。
func (s *Store) InsertDocument(ctx context.Context, tenantID int64, docNo string, generatedBy *int64, pdf []byte) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `INSERT INTO tenant_documents (tenant_id, doc_type, doc_no, generated_by, file_size, content)
		VALUES ($1,'report',$2,$3,$4,$5) RETURNING id`, tenantID, docNo, generatedBy, len(pdf), pdf).Scan(&id)
	return id, err
}

// NextDocNo 生成 LC-RP-YYYY-NNNN 编号（撞号由唯一索引兜底，调用方重试）。
func (s *Store) NextDocNo(ctx context.Context, year int) (string, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(NULLIF(regexp_replace(doc_no,'^LC-RP-[0-9]{4}-',''),'')::int),0)+1
		FROM tenant_documents WHERE doc_no LIKE $1`, fmt.Sprintf("LC-RP-%d-%%", year)).Scan(&n)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("LC-RP-%d-%04d", year, n), nil
}

// Document 取 PDF。
func (s *Store) Document(ctx context.Context, tenantID, docID int64) ([]byte, string, error) {
	var content []byte
	var docNo string
	err := s.pool.QueryRow(ctx, `SELECT content, doc_no FROM tenant_documents WHERE id=$1 AND tenant_id=$2 AND doc_type='report'`,
		docID, tenantID).Scan(&content, &docNo)
	return content, docNo, err
}

// ErrNotFound 报告不存在。
var ErrNotFound = errors.New("report not found")

// ErrPromptNotFound 提示词未配置。
var ErrPromptNotFound = errors.New("prompt not configured")

// TenantBasic 机构基本信息（渲染与素材包用）。
type TenantBasic struct {
	ID   int64
	Name string
}

// Tenant 读取机构名。
func (s *Store) Tenant(ctx context.Context, tenantID int64) (*TenantBasic, error) {
	var t TenantBasic
	err := s.pool.QueryRow(ctx, `SELECT id, name FROM tenants WHERE id=$1`, tenantID).Scan(&t.ID, &t.Name)
	return &t, err
}

// Advisor 专属顾问（员工档案）。
type Advisor struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Phone string `json:"phone"`
}

// LoadAdvisor 读取专属顾问。
func (s *Store) LoadAdvisor(ctx context.Context, tenantID, employeeID int64) (*Advisor, error) {
	var a Advisor
	err := s.pool.QueryRow(ctx, `SELECT id, name, COALESCE(phone,'') FROM employees WHERE id=$1 AND tenant_id=$2`,
		employeeID, tenantID).Scan(&a.ID, &a.Name, &a.Phone)
	return &a, err
}

// marshalJSON 小工具。
func marshalJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

var _ = time.Now

// Progress 生成进度（按章节任务统计）。
type Progress struct {
	Total   int    `json:"total"`
	Done    int    `json:"done"`
	Failed  int    `json:"failed"`
	Current string `json:"current"`
	Percent int    `json:"percent"`
}

// Progress 读取进度。
func (s *Store) Progress(ctx context.Context, reportID int64) (*Progress, error) {
	var p Progress
	// 质检任务（qa）异步运行、不计入章节进度，否则章节写完会多出一行让百分比回退
	err := s.pool.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE status='done'),
		count(*) FILTER (WHERE status='failed')
		FROM institution_report_jobs WHERE report_id=$1 AND chapter <> 'qa'`, reportID).
		Scan(&p.Total, &p.Done, &p.Failed)
	if err != nil {
		return nil, err
	}
	_ = s.pool.QueryRow(ctx, `SELECT chapter FROM institution_report_jobs
		WHERE report_id=$1 AND status='running' ORDER BY id DESC LIMIT 1`, reportID).Scan(&p.Current)
	if p.Total > 0 {
		p.Percent = p.Done * 100 / p.Total
	}
	return &p, nil
}

// ClearJobs 重新生成前清掉旧任务，保证进度只统计本次。
func (s *Store) ClearJobs(ctx context.Context, reportID int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM institution_report_jobs WHERE report_id=$1`, reportID)
	return err
}

// PrepareJobs 生成前把所有章节登记为 pending，进度从 0 开始且总数稳定。
func (s *Store) PrepareJobs(ctx context.Context, reportID int64, chapters []string) error {
	for _, ch := range chapters {
		if _, err := s.pool.Exec(ctx, `INSERT INTO institution_report_jobs (report_id, chapter, round, status)
			VALUES ($1,$2,3,'pending')`, reportID, ch); err != nil {
			return err
		}
	}
	return nil
}

// EnsureJob 确保某章节任务行存在（异步质检用，不计入进度）。
func (s *Store) EnsureJob(ctx context.Context, reportID int64, chapter string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO institution_report_jobs (report_id, chapter, round, status)
		SELECT $1,$2,3,'pending'
		WHERE NOT EXISTS (SELECT 1 FROM institution_report_jobs WHERE report_id=$1 AND chapter=$2)`, reportID, chapter)
	return err
}

// StartJob 把章节任务置为 running。
func (s *Store) StartJob(ctx context.Context, reportID int64, chapter string) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_report_jobs SET status='running', started_at=now()
		WHERE id = (SELECT id FROM institution_report_jobs WHERE report_id=$1 AND chapter=$2 ORDER BY id DESC LIMIT 1)`,
		reportID, chapter)
	return err
}

// SetCover 保存封面配置。
func (s *Store) SetCover(ctx context.Context, id int64, cover []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET cover=$2::jsonb, updated_at=now() WHERE id=$1`, id, string(cover))
	return err
}

// ReportRow 工作台列表行（含机构名）。
type ReportRow struct {
	Report
	TenantName string `json:"tenant_name"`
}

// ListAll 跨机构列表。
func (s *Store) ListAll(ctx context.Context, status string, limit int) ([]ReportRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id, r.tenant_id, r.period_from, r.period_to, r.status, r.prompt_version,
		r.template_version, r.model_code, r.content::text, r.qa::text, r.data_snapshot::text, r.cover::text, r.version, r.selected_insights::text, r.selected_compliance::text, r.selected_followup::text,
		r.advisor_employee_id, r.generated_by, r.reviewed_by, r.reviewed_at, r.document_id, r.error_message,
		r.trace_id, r.created_at, r.updated_at, t.name
		FROM institution_reports r JOIN tenants t ON t.id = r.tenant_id
		WHERE ($1='' OR r.status=$1) ORDER BY r.created_at DESC LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ReportRow, 0, limit)
	for rows.Next() {
		var r Report
		var name string
		if err := rows.Scan(&r.ID, &r.TenantID, &r.PeriodFrom, &r.PeriodTo, &r.Status, &r.PromptVersion,
			&r.TemplateVersion, &r.ModelCode, &r.Content, &r.QA, &r.DataSnapshot, &r.Cover, &r.Version, &r.SelectedInsights, &r.SelectedCompliance, &r.SelectedFollowup, &r.AdvisorEmployee,
			&r.GeneratedBy, &r.ReviewedBy, &r.ReviewedAt, &r.DocumentID, &r.ErrorMessage, &r.TraceID,
			&r.CreatedAt, &r.UpdatedAt, &name); err != nil {
			return nil, err
		}
		r.Content, r.QA, r.DataSnapshot = "", "", ""
		out = append(out, ReportRow{Report: r, TenantName: name})
	}
	return out, rows.Err()
}

// Counts 状态计数（跨机构）。
func (s *Store) Counts(ctx context.Context) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT status, count(*) FROM institution_reports GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, nil
}

// DueTrial 试用期今天到期的机构。
type DueTrial struct {
	TenantID int64     `json:"tenant_id"`
	Name     string    `json:"name"`
	From     time.Time `json:"trial_from"`
	To       time.Time `json:"trial_to"`
}

// DueTrials 返回 new_system_trial_ends_at 落在 [start, end) 的机构。
func (s *Store) DueTrials(ctx context.Context, start, end time.Time) ([]DueTrial, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, new_system_trial_started_at, new_system_trial_ends_at
		FROM tenants WHERE new_system_trial_ends_at >= $1 AND new_system_trial_ends_at < $2
		AND new_system_trial_started_at IS NOT NULL ORDER BY id`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueTrial
	for rows.Next() {
		var d DueTrial
		if err := rows.Scan(&d.TenantID, &d.Name, &d.From, &d.To); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RecordingCount 期内录音数。
func (s *Store) RecordingCount(ctx context.Context, tenantID int64, from, to time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM recordings WHERE tenant_id=$1 AND deleted_at IS NULL
		AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		AND COALESCE(is_demo,false) = false`, tenantID, from, to).Scan(&n)
	return n, err
}

// HasReportForPeriod 本期是否已有报告。
func (s *Store) HasReportForPeriod(ctx context.Context, tenantID int64, from, to time.Time) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM institution_reports
		WHERE tenant_id=$1 AND period_from=$2::date AND period_to=$3::date`, tenantID, from.Format("2006-01-02"), to.Format("2006-01-02")).Scan(&n)
	return n > 0, err
}

// Delete 删除报告及其任务/修订（文档行保留的话会成孤儿，故不删 tenant_documents）。
func (s *Store) Delete(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM institution_reports WHERE id=$1`, id)
	return err
}

// NextVersion 同机构同周期的下一个版本号。
func (s *Store) NextVersion(ctx context.Context, tenantID int64, from, to string) (int, error) {
	var v int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM institution_reports
		WHERE tenant_id=$1 AND period_from=$2::date AND period_to=$3::date`, tenantID, from, to).Scan(&v)
	if err != nil {
		return 1, err
	}
	return v, nil
}

// FindByPeriod 同机构同周期的已有报告（取最新一版）。
func (s *Store) FindByPeriod(ctx context.Context, tenantID int64, from, to string) (*Report, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+reportColumns+` FROM institution_reports
		WHERE tenant_id=$1 AND period_from=$2::date AND period_to=$3::date
		ORDER BY version DESC LIMIT 1`, tenantID, from, to)
	r, err := scanReport(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ResetContent 重新生成前清空正文与质检（避免上一版残留章节）。
func (s *Store) ResetContent(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET content='{}'::jsonb, qa='{}'::jsonb, error_message='', updated_at=now() WHERE id=$1`, id)
	return err
}

// SetSelectedComplianceStrings 保存合规勾选（uuid 字符串数组）。
func (s *Store) SetSelectedComplianceStrings(ctx context.Context, id int64, ids []string) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET selected_compliance=$2::jsonb, updated_at=now() WHERE id=$1`, id, marshalJSON(ids))
	return err
}

// SetSelectedCompliance / SetSelectedFollowup 保存体验段勾选。
func (s *Store) SetSelectedCompliance(ctx context.Context, id int64, ids []int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET selected_compliance=$2::jsonb, updated_at=now() WHERE id=$1`, id, marshalJSON(ids))
	return err
}

func (s *Store) SetSelectedFollowup(ctx context.Context, id int64, ids []int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET selected_followup=$2::jsonb, updated_at=now() WHERE id=$1`, id, marshalJSON(ids))
	return err
}

// SetSelectedInsights 保存勾选的灵感 id 列表。
func (s *Store) SetSelectedInsights(ctx context.Context, id int64, ids []int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE institution_reports SET selected_insights=$2::jsonb, updated_at=now() WHERE id=$1`, id, marshalJSON(ids))
	return err
}

// ListGenerating 列出生成中的报告（用于服务重启后续跑）。
func (s *Store) ListGenerating(ctx context.Context) ([]*Report, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+reportColumns+` FROM institution_reports WHERE status='generating'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CopyAsNewVersion 基于某版本复制出下一版草稿（正文/封面/选材全部沿用）。
func (s *Store) CopyAsNewVersion(ctx context.Context, tenantID, id int64) (int64, error) {
	var newID int64
	err := s.pool.QueryRow(ctx, `INSERT INTO institution_reports
		(tenant_id, period_from, period_to, status, prompt_version, template_version, model_code,
		 content, qa, data_snapshot, cover, version, selected_insights, selected_compliance, selected_followup,
		 advisor_employee_id, generated_by)
		SELECT tenant_id, period_from, period_to, 'awaiting_review', prompt_version, template_version, model_code,
		 content, qa, data_snapshot, cover, version + 1, selected_insights, selected_compliance, selected_followup,
		 advisor_employee_id, generated_by
		FROM institution_reports WHERE id=$1 AND tenant_id=$2
		RETURNING id`, id, tenantID).Scan(&newID)
	return newID, err
}
