package institutionreport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Service 报告业务编排。
type Service struct {
	store    *Store
	gen      *Generator
	renderer *Renderer
	llm      *llmgateway.Client
	// maxChapters 限制 P0 阶段的章节数（0 = 全部）。
	maxChapters int
}

// NewService 创建 Service。
func NewService(pool *pgxpool.Pool, llm *llmgateway.Client, chromePath string) *Service {
	return &Service{
		store:    NewStore(pool),
		gen:      NewGenerator(pool, llm),
		renderer: NewRenderer(chromePath),
		llm:      llm,
	}
}

// Store 暴露存储层。
func (s *Service) Store() *Store { return s.store }

// Create 创建报告。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Report, error) {
	if in.TenantID == 0 {
		return nil, fmt.Errorf("tenant_id required")
	}
	if in.PeriodFrom == "" || in.PeriodTo == "" {
		return nil, fmt.Errorf("period_from/period_to required")
	}
	return s.store.Create(ctx, in)
}

// List 列表。
func (s *Service) List(ctx context.Context, tenantID int64, status string) ([]*Report, error) {
	return s.store.List(ctx, tenantID, status, 50)
}

// Get 详情。
func (s *Service) Get(ctx context.Context, tenantID, id int64) (*Report, error) {
	return s.store.Get(ctx, tenantID, id)
}

// Generate 异步生成整份报告。
func (s *Service) Generate(ctx context.Context, tenantID, id int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusGenerating {
		return fmt.Errorf("报告正在生成中")
	}
	if err := s.store.SetStatus(ctx, id, StatusGenerating, ""); err != nil {
		return err
	}
	go s.runGeneration(context.Background(), tenantID, rep)
	return nil
}

func (s *Service) runGeneration(ctx context.Context, tenantID int64, rep *Report) {
	fail := func(err error) {
		slog.Error("institution report generation failed", "report_id", rep.ID, "error", err)
		_ = s.store.SetStatus(ctx, rep.ID, StatusFailed, truncate(err.Error(), 500))
	}

	// 素材包
	pack, err := s.gen.DataPack(ctx, tenantID, rep.PeriodFrom, rep.PeriodTo)
	if err != nil {
		fail(err)
		return
	}
	snapshot := map[string]any{
		"period_from": rep.PeriodFrom.Format("2006-01-02"),
		"period_to":   rep.PeriodTo.Format("2006-01-02"),
		"generated":   time.Now().Format("2006-01-02 15:04"),
	}
	_ = s.store.SetSnapshot(ctx, rep.ID, marshalJSON(snapshot))

	system, sysVersion, err := s.loadSystemPrompt(ctx)
	if err != nil {
		fail(err)
		return
	}
	taskFinding, findingVersion, _ := s.loadPromptText(ctx, "institution_health_report_r3")
	taskCase, caseVersion, _ := s.loadPromptText(ctx, "institution_health_report_r4")
	taskChapter, chapterVersion, _ := s.loadPromptText(ctx, "institution_health_report_chapter")

	promptVersion := sysVersion + "|" + findingVersion + "|" + caseVersion + "|" + chapterVersion
	_ = s.store.SetMeta(ctx, rep.ID, promptVersion, "qwen3.8-max", "")

	// 第一轮：问题识别（拿到本章要写的问题，避免五个发现写同一件事）
	issues := s.runIssues(ctx, tenantID, system, pack)
	snapshot["issues"] = issues
	_ = s.store.SetSnapshot(ctx, rep.ID, marshalJSON(snapshot))

	chapters := map[string]string{}
	for _, ch := range Chapters {
		task := taskChapter
		code := "institution_health_report_chapter"
		version := chapterVersion
		switch {
		case strings.HasPrefix(ch, "finding_"):
			task, code, version = taskFinding, "institution_health_report_r3", findingVersion
		case strings.HasPrefix(ch, "case_"):
			task, code, version = taskCase, "institution_health_report_r4", caseVersion
		}
		if task == "" {
			task = "按生成设计文档要求写本章。"
		}
		_ = s.store.InsertJob(ctx, rep.ID, ch, 3, code, version)
		hint := ""
		if strings.HasPrefix(ch, "finding_") && len(issues) > 0 {
			idx := int(ch[len("finding_")-1] - '1')
			if idx >= 0 && idx < len(issues) {
				hint = fmt.Sprintf("【本章要写的发现】%s\n【定性】%s\n【判断】%s\n只写这一件，不要写其他发现。",
					issues[idx].Title, issues[idx].Kind, issues[idx].Judgment)
			}
		}
		if hint != "" {
			task = task + "\n\n" + hint
		}
		md, err := s.gen.GenerateChapter(ctx, tenantID, system, task, pack, ch)
		if err != nil {
			_ = s.store.FinishJob(ctx, rep.ID, ch, false, err.Error())
			fail(fmt.Errorf("章节 %s: %w", ch, err))
			return
		}
		_ = s.store.FinishJob(ctx, rep.ID, ch, true, "")
		if ch != "finding_1" {
			md = stripThesisLead(md)
		}
		_ = s.store.SetChapter(ctx, rep.ID, ch, md)
		chapters[ch] = md
	}

	// 质检
	qa, err := s.runQA(ctx, tenantID, system, chapters)
	if err == nil {
		_ = s.store.SetQA(ctx, rep.ID, marshalJSON(qa))
	}

	_ = s.store.SetStatus(ctx, rep.ID, StatusAwaitingReview, "")
}

func (s *Service) runQA(ctx context.Context, tenantID int64, system string, chapters map[string]string) (map[string]any, error) {
	task, _, err := s.loadPromptText(ctx, "institution_health_report_r5")
	if err != nil || task == "" {
		return nil, fmt.Errorf("qa prompt missing")
	}
	var draft strings.Builder
	for _, ch := range Chapters {
		if md := strings.TrimSpace(chapters[ch]); md != "" {
			fmt.Fprintf(&draft, "\n\n## %s\n\n%s", ch, md)
		}
	}
	resp, err := s.llm.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "operation-console",
		CallerModule:  "trial_report",
		FunctionType:  "institution_health_report",
		Provider:      "dashscope",
		ModelCode:     "qwen3.8-max",
		Messages: []llmgateway.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: task + "\n\n【成稿】\n" + draft.String()},
		},
		Params: &llmgateway.Params{Temperature: 0.1, MaxTokens: 6000, TimeoutSeconds: 600},
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"raw": resp.Content}
	var parsed map[string]any
	if json.Unmarshal([]byte(extractJSON(resp.Content)), &parsed) == nil {
		out["result"] = parsed
	}
	return out, nil
}

// Approve 定稿。
func (s *Service) Approve(ctx context.Context, tenantID, id, reviewer int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status != StatusAwaitingReview && rep.Status != StatusApproved {
		return fmt.Errorf("当前状态不支持定稿：%s", rep.Status)
	}
	return s.store.Approve(ctx, id, reviewer)
}

// SaveChapter 人工编辑。
func (s *Service) SaveChapter(ctx context.Context, tenantID, id int64, chapter, md string, editor *int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusGenerating {
		return fmt.Errorf("生成中不可编辑")
	}
	if rep.Status == StatusRendered {
		return fmt.Errorf("已定稿并出 PDF，如需修改请另存新版本")
	}
	valid := false
	for _, ch := range Chapters {
		if ch == chapter {
			valid = true
		}
	}
	if !valid {
		return fmt.Errorf("未知章节：%s", chapter)
	}
	return s.store.SaveEditedChapter(ctx, id, chapter, md, editor)
}

// Render 渲染 PDF 并留档。
func (s *Service) Render(ctx context.Context, tenantID, id int64, operator *int64) (int64, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return 0, err
	}
	if rep.Status != StatusApproved && rep.Status != StatusRendered {
		return 0, fmt.Errorf("请先定稿再生成 PDF：当前状态 %s", rep.Status)
	}
	tenant, err := s.store.Tenant(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	advisorName, advisorPhone := "", ""
	if rep.AdvisorEmployee != nil {
		if a, err := s.store.LoadAdvisor(ctx, tenantID, *rep.AdvisorEmployee); err == nil {
			advisorName, advisorPhone = a.Name, a.Phone
		}
	}
	var chapters map[string]string
	_ = json.Unmarshal([]byte(rep.Content), &chapters)
	if chapters == nil {
		chapters = map[string]string{}
	}
	snapshot := time.Now().Format("2006-01-02")
	var snapMeta map[string]any
	if json.Unmarshal([]byte(rep.DataSnapshot), &snapMeta) == nil {
		if v, ok := snapMeta["generated"].(string); ok && v != "" {
			snapshot = v
		}
	}
	pdf, err := s.renderer.Render(ctx, tenant.Name, advisorName, advisorPhone, snapshot, chapters)
	if err != nil {
		return 0, err
	}
	docNo, err := s.store.NextDocNo(ctx, time.Now().Year())
	if err != nil {
		return 0, err
	}
	docID, err := s.store.InsertDocument(ctx, tenantID, docNo, operator, pdf)
	if err != nil {
		return 0, err
	}
	if err := s.store.SetDocument(ctx, id, docID); err != nil {
		return 0, err
	}
	return docID, nil
}

// Document 取 PDF。
func (s *Service) Document(ctx context.Context, tenantID, docID int64) ([]byte, string, error) {
	return s.store.Document(ctx, tenantID, docID)
}

func (s *Service) loadSystemPrompt(ctx context.Context) (string, string, error) {
	p, err := s.store.LoadPrompt(ctx, "institution_health_report_system")
	if err != nil {
		return "", "", fmt.Errorf("提示词未配置：institution_health_report_system（%w）", err)
	}
	return p.System, p.Version, nil
}

func (s *Service) loadPromptText(ctx context.Context, code string) (string, string, error) {
	p, err := s.store.LoadPrompt(ctx, code)
	if err != nil {
		return "", "", err
	}
	text := p.Template
	if strings.TrimSpace(text) == "" {
		text = p.System
	}
	return text, p.Version, nil
}

func extractJSON(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// dedupeThesis 去掉与已生成章节重复的首段（模型常在每个发现里重复总论点句）。
func dedupeThesis(md string, seen map[string]string) string {
	lines := strings.Split(md, "\n")
	// 找第一个非空、非注释段
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "<!--") {
			continue
		}
		for _, prev := range seen {
			if strings.Contains(prev, t) && len([]rune(t)) > 8 {
				// 该段已出现过：删掉这一段
				lines = append(lines[:i], lines[i+1:]...)
				return strings.TrimSpace(strings.Join(lines, "\n"))
			}
		}
		break
	}
	return md
}

// Issue 第一轮识别出的一个问题。
type Issue struct {
	Title    string `json:"title"`
	Kind     string `json:"kind"`
	Judgment string `json:"judgment"`
}

// runIssues 调第一轮提示词，解析出问题列表；失败返回空（各章退化为通用写法）。
func (s *Service) runIssues(ctx context.Context, tenantID int64, system, pack string) []Issue {
	task, _, err := s.loadPromptText(ctx, "institution_health_report_r1")
	if err != nil || task == "" {
		return nil
	}
	resp, err := s.llm.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "operation-console",
		CallerModule:  "trial_report",
		FunctionType:  "institution_health_report",
		Provider:      "dashscope",
		ModelCode:     "qwen3.8-max",
		Messages: []llmgateway.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: task + "\n\n【数据包】\n" + pack},
		},
		Params: &llmgateway.Params{Temperature: 0.3, MaxTokens: 2000, TimeoutSeconds: 300},
	})
	if err != nil {
		return nil
	}
	var payload struct {
		Findings []struct {
			Title    string `json:"title"`
			Kind     string `json:"kind"`
			Judgment string `json:"judgment"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(extractJSON(resp.Content)), &payload); err != nil {
		return nil
	}
	out := make([]Issue, 0, len(payload.Findings))
	for _, f := range payload.Findings {
		if strings.TrimSpace(f.Title) == "" {
			continue
		}
		out = append(out, Issue{Title: f.Title, Kind: f.Kind, Judgment: f.Judgment})
	}
	return out
}

// stripThesisLead 去掉非首章开头的总论点句（模型常在每个发现里重复）。
func stripThesisLead(md string) string {
	lines := strings.Split(md, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "<!--") {
			continue
		}
		if strings.Contains(t, "诊室里你把病讲透了") || strings.Contains(t, "患者在诊室外就做了决定") {
			lines = append(lines[:i], lines[i+1:]...)
			return strings.TrimSpace(strings.Join(lines, "\n"))
		}
		break
	}
	return md
}
