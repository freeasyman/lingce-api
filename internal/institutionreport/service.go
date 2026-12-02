package institutionreport

import (
	"context"
	"regexp"
	"sort"
	"strconv"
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
	selector *InsightSelector
	// maxChapters 限制 P0 阶段的章节数（0 = 全部）。
	maxChapters int
}

// NewService 创建 Service。
func NewService(pool *pgxpool.Pool, llm *llmgateway.Client, chromePath string) *Service {
	svc := &Service{
		store:    NewStore(pool),
		gen:      NewGenerator(pool, llm),
		renderer: NewRenderer(chromePath),
		llm:      llm,
		selector: NewInsightSelector(pool),
	}
	// 启动续跑：进程重启导致生成中断的报告，自动重新生成（不再标记失败）
	go func() {
		time.Sleep(5 * time.Second)
		ctx := context.Background()
		rows, err := svc.store.ListGenerating(ctx)
		if err != nil {
			slog.Warn("resume interrupted reports: list failed", "error", err)
			return
		}
		for _, r := range rows {
			if err := svc.store.ClearJobs(ctx, r.ID); err != nil {
				continue
			}
			slog.Info("resuming interrupted report generation", "report_id", r.ID, "tenant_id", r.TenantID)
			go svc.runGeneration(ctx, r.TenantID, r)
		}
	}()
	return svc
}

// Store 暴露存储层。
func (s *Service) Store() *Store { return s.store }

// ErrExists 同机构同周期已有未定稿报告。
type ErrExists struct {
	ReportID int64
	Status   string
	Version  int
}

func (e *ErrExists) Error() string {
	return fmt.Sprintf("本期已有报告 #%d（%s，第 %d 版）。重新生成会覆盖它；已定稿则另存新版本。", e.ReportID, e.Status, e.Version)
}

// Create 创建报告。同机构同周期只保留一份「当前报告」：
// 已有且未出 PDF → 返回 ErrExists（由调用方决定覆盖重建）；已出 PDF → 另存新版本。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Report, error) {
	if in.TenantID == 0 {
		return nil, fmt.Errorf("tenant_id required")
	}
	if in.PeriodFrom == "" || in.PeriodTo == "" {
		return nil, fmt.Errorf("period_from/period_to required")
	}
	existing, err := s.store.FindByPeriod(ctx, in.TenantID, in.PeriodFrom, in.PeriodTo)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Status != StatusRendered {
		return nil, &ErrExists{ReportID: existing.ID, Status: existing.Status, Version: existing.Version}
	}
	return s.store.Create(ctx, in)
}

// Regenerate 覆盖重建：清空正文与任务后重新生成（同一份报告，不新增行）。
func (s *Service) Regenerate(ctx context.Context, tenantID, id int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusRendered {
		return fmt.Errorf("已出 PDF 的报告不能覆盖，请另存新版本")
	}
	if err := s.store.ResetContent(ctx, id); err != nil {
		return err
	}
	return s.Generate(ctx, tenantID, id)
}

// Insights 返回选材候选清单。
func (s *Service) Insights(ctx context.Context, tenantID, id int64) ([]InsightCandidate, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	var sel []int64
	_ = json.Unmarshal([]byte(rep.SelectedInsights), &sel)
	return s.selector.Candidates(ctx, tenantID, rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02"), sel)
}

// ExperienceCandidates 按段返回候选。
func (s *Service) ExperienceCandidates(ctx context.Context, tenantID, id int64, section string) (any, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	from, to := rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02")
	switch section {
	case "compliance":
		var sel []string
		_ = json.Unmarshal([]byte(rep.SelectedCompliance), &sel)
		return s.selector.ComplianceCandidates(ctx, tenantID, from, to, sel)
	case "followup":
		var sel []int64
		_ = json.Unmarshal([]byte(rep.SelectedFollowup), &sel)
		return s.selector.FollowupCandidates(ctx, tenantID, from, to, sel)
	default:
		var sel []int64
		_ = json.Unmarshal([]byte(rep.SelectedInsights), &sel)
		return s.selector.Candidates(ctx, tenantID, from, to, sel)
	}
}

// SelectExperience 保存勾选（section ∈ insights|compliance|followup）。
func (s *Service) SelectExperience(ctx context.Context, tenantID, id int64, section string, ids []int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusGenerating || rep.Status == StatusRendered {
		return fmt.Errorf("当前状态不可修改选材：%s", rep.Status)
	}
	switch section {
	case "compliance":
		strIDs := make([]string, 0, len(ids))
		for _, v := range ids {
			if v > 0 {
				strIDs = append(strIDs, fmt.Sprintf("%d", v))
			}
		}
		return s.store.SetSelectedComplianceStrings(ctx, id, strIDs)
	case "followup":
		return s.store.SetSelectedFollowup(ctx, id, ids)
	default:
		return s.store.SetSelectedInsights(ctx, id, ids)
	}
}

// SelectInsights 保存勾选。
func (s *Service) SelectInsights(ctx context.Context, tenantID, id int64, ids []int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusGenerating || rep.Status == StatusRendered {
		return fmt.Errorf("当前状态不可修改选材：%s", rep.Status)
	}
	return s.store.SetSelectedInsights(ctx, id, ids)
}

// List 列表。
func (s *Service) List(ctx context.Context, tenantID int64, status string) ([]*Report, error) {
	return s.store.List(ctx, tenantID, status, 50)
}

// ListAll 跨机构列表（工作台）。
func (s *Service) ListAll(ctx context.Context, status string) ([]ReportRow, error) {
	return s.store.ListAll(ctx, status, 100)
}

// Counts 状态计数。
func (s *Service) Counts(ctx context.Context) (map[string]int, error) {
	return s.store.Counts(ctx)
}

// Insufficient 数据不足的机构（到期未生成）。
type Insufficient struct {
	TenantID int64  `json:"tenant_id"`
	Name     string `json:"name"`
	Recorded int    `json:"recorded"`
}

// AutoScan 到期扫描：试用期今天到期 + 期内录音≥3 通 + 本期无报告 → 自动生成。
// 返回本次创建的机构、数据不足的机构。
func (s *Service) AutoScan(ctx context.Context, now time.Time) ([]string, []Insufficient, error) {
	sh, _ := time.LoadLocation("Asia/Shanghai")
	today := now.In(sh)
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, sh)
	end := start.AddDate(0, 0, 1)

	due, err := s.store.DueTrials(ctx, start, end)
	if err != nil {
		return nil, nil, err
	}
	var created []string
	var insufficient []Insufficient
	for _, d := range due {
		n, err := s.store.RecordingCount(ctx, d.TenantID, d.From, d.To)
		if err != nil {
			continue
		}
		if n < 3 {
			insufficient = append(insufficient, Insufficient{TenantID: d.TenantID, Name: d.Name, Recorded: n})
			continue
		}
		has, err := s.store.HasReportForPeriod(ctx, d.TenantID, d.From, d.To)
		if err != nil || has {
			continue
		}
		rep, err := s.Create(ctx, CreateInput{
			TenantID:   d.TenantID,
			PeriodFrom: d.From.Format("2006-01-02"),
			PeriodTo:   d.To.Format("2006-01-02"),
		})
		if err != nil {
			continue
		}
		if err := s.Generate(ctx, d.TenantID, rep.ID); err != nil {
			continue
		}
		created = append(created, d.Name)
	}
	return created, insufficient, nil
}

// StartScheduler 启动到期扫描定时器：每 30 分钟检查一次，每天 00:00–00:30 之间执行一次。
func (s *Service) StartScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		lastDate := ""
		run := func() {
			sh, _ := time.LoadLocation("Asia/Shanghai")
			now := time.Now().In(sh)
			key := now.Format("2006-01-02")
			if lastDate == key || now.Hour() != 0 {
				return
			}
			lastDate = key
			created, insufficient, err := s.AutoScan(context.Background(), now)
			if err != nil {
				slog.Error("report auto-scan failed", "error", err)
				return
			}
			slog.Info("report auto-scan done", "created", created, "insufficient", insufficient)
		}
		run()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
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
	if err := s.store.ClearJobs(ctx, id); err != nil {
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
	pack, sections, err := s.gen.DataPackSections(ctx, tenantID, rep.PeriodFrom, rep.PeriodTo)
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

	// 选材：勾选为空则自动初选前 5；写入素材包供模型评述（展台由渲染器排版）
	_, pack = s.resolveInsights(ctx, rep, pack)
	_, pack = s.resolveCompliance(ctx, rep, pack)
	_, pack = s.resolveFollowup(ctx, rep, pack)

	// 第一轮：问题识别（拿到本章要写的问题，避免五个发现写同一件事）
	issues := s.runIssues(ctx, tenantID, system, pack)
	snapshot["issues"] = issues
	_ = s.store.SetSnapshot(ctx, rep.ID, marshalJSON(snapshot))

	expected := make([]string, 0, len(Chapters))
	expected = append(expected, "basics")
	for i := range issues {
		expected = append(expected, fmt.Sprintf("finding_%d", i+1))
	}
	expected = append(expected, "case_1", "case_2", "insight_review", "compliance_review", "followup_review", "holes", "products", "closing")
	_ = s.store.PrepareJobs(ctx, rep.ID, expected)

	chapters := map[string]string{}
	for _, ch := range Chapters {
		task := taskChapter
		switch {
		case strings.HasPrefix(ch, "finding_"):
			task = taskFinding
		case strings.HasPrefix(ch, "case_"):
			task = taskCase
		}
		if task == "" {
			task = "按生成设计文档要求写本章。"
		}
		if strings.HasPrefix(ch, "finding_") {
			idx := int(ch[len(ch)-1] - '1')
			if idx >= len(issues) {
				// 没有分配到这个发现：不生成，避免凑数重复（也不建任务，进度按实际章节算）
				continue
			}
		}
		_ = s.store.StartJob(ctx, rep.ID, ch)
		chapterTask := task
		chapterPack := pack
		if (strings.HasPrefix(ch, "finding_") || strings.HasPrefix(ch, "case_")) && len(issues) > 0 {
			idx := int(ch[len(ch)-1] - '1')
			if idx < 0 {
				idx = 0
			}
			if idx >= len(issues) {
				idx = len(issues) - 1
			}
			ids := sortedRecordingIDs(sections)
			if len(ids) > 0 {
				base := 0
				if strings.HasPrefix(ch, "case_") {
					base = len(ids) / 2
				}
				rid := ids[(base+idx)%len(ids)]
				// 素材包逐通明细标题从「### 录音」改为「### 对话」；两者都兼容，
				// 找不到标题时把本节追加到包尾，绝不切片 -1（否则 slice bounds panic）。
				globalPack := ""
				if i := strings.Index(pack, "\n### 对话 "); i >= 0 {
					globalPack = pack[:i]
				} else if i := strings.Index(pack, "\n### 录音 "); i >= 0 {
					globalPack = pack[:i]
				} else {
					globalPack = pack
				}
				chapterPack = globalPack + "\n" + sections[rid]
			}
		}
		if strings.HasPrefix(ch, "case_") {
			numCN := "一"
			if strings.HasSuffix(ch, "2") {
				numCN = "二"
			}
			chapterTask = task + fmt.Sprintf("\n\n第一行必须写小节标题：### 案例%s：<对句标题>（≤22 字，判断+代价）\n允许全章 1–2 处 **加粗**（关键数字或代价句）。\n", numCN)
		}
		if strings.HasPrefix(ch, "finding_") && len(issues) > 0 {
			idx := int(ch[len(ch)-1] - '1')
			if idx >= 0 && idx < len(issues) {
				chapterTask = task + fmt.Sprintf("\n\n【本章唯一主题】%s（%s）\n【本章判断】%s\n\n"+
					"硬约束：\n1. 只写这一件，禁止写其它发现；\n2. 不得复述总论点句；\n"+
					"3. 证据只能从数据包里挑与本章主题相关的原话，禁止使用其它发现已用过的原句；\n"+
					"4. 第一行写章节标题：### 发现%s：%s",
					issues[idx].Title, issues[idx].Kind, issues[idx].Judgment, ch[len("finding_"):], issues[idx].Title)
			}
		}
		md, err := s.gen.GenerateChapter(ctx, tenantID, system, chapterTask, chapterPack, ch)
		if err != nil {
			_ = s.store.FinishJob(ctx, rep.ID, ch, false, err.Error())
			fail(fmt.Errorf("章节 %s: %w", ch, err))
			return
		}
		_ = s.store.FinishJob(ctx, rep.ID, ch, true, "")
		if ch != "finding_1" {
			md = stripThesisLead(md)
		}
		if strings.HasPrefix(ch, "finding_") && len(issues) > 0 {
			idx := int(ch[len(ch)-1] - '1')
			if idx >= 0 && idx < len(issues) {
				md = forceFindingTitle(md, ch[len("finding_"):], issues[idx].Title)
			}
		}
		if reused := reusedQuote(md, chapters); reused != "" && strings.HasPrefix(ch, "finding_") {
			retryTask := chapterTask + fmt.Sprintf("\n\n注意：你上一稿复用了其它发现的引语「%s」，本章必须换用其它证据。", truncate(reused, 40))
			if md2, err2 := s.gen.GenerateChapter(ctx, tenantID, system, retryTask, chapterPack, ch); err2 == nil && strings.TrimSpace(md2) != "" {
				md = md2
			}
		}
		// 标题最后统一强制（重跑也不丢失）
		if strings.HasPrefix(ch, "finding_") && len(issues) > 0 {
			idx := int(ch[len(ch)-1] - '1')
			if idx >= 0 && idx < len(issues) {
				md = forceFindingTitle(md, ch[len("finding_"):], issues[idx].Title)
			}
		}
		if strings.HasPrefix(ch, "case_") {
			numCN := "一"
			if strings.HasSuffix(ch, "2") {
				numCN = "二"
			}
			md = forceCaseTitle(md, numCN)
		}
		_ = s.store.SetChapter(ctx, rep.ID, ch, md)
		chapters[ch] = md
	}

	// 章节写完立即转「待审核」，质检放后台跑（不阻塞报告可用）
	_ = s.store.SetStatus(ctx, rep.ID, StatusAwaitingReview, "")
	s.qaAsync(ctx, tenantID, system, chapters, pack, rep.ID)
}

// qaAsync 后台质检：完成回填 qa，失败只记日志（不影响报告状态）。
func (s *Service) qaAsync(ctx context.Context, tenantID int64, system string, chapters map[string]string, pack string, reportID int64) {
	go func() {
		bg := context.Background()
		_ = s.store.EnsureJob(bg, reportID, "qa")
		_ = s.store.StartJob(bg, reportID, "qa")
		qa, err := s.runQA(bg, tenantID, system, chapters, pack)
		if err == nil {
			_ = s.store.SetQA(bg, reportID, marshalJSON(qa))
			_ = s.store.FinishJob(bg, reportID, "qa", true, "")
			return
		}
		slog.Warn("report qa failed", "report_id", reportID, "error", err)
		_ = s.store.FinishJob(bg, reportID, "qa", false, err.Error())
	}()
}

func (s *Service) runQA(ctx context.Context, tenantID int64, system string, chapters map[string]string, pack string) (map[string]any, error) {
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
		ModelCode:     "qwen3.8-flash",
		Messages: []llmgateway.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: task + "\n\n【素材包（判定依据，判断无来源前必须在此检索）】\n" + truncate(pack, 30000) + "\n\n【成稿】\n" + draft.String()},
		},
		Params: &llmgateway.Params{Temperature: 0.1, MaxTokens: 4000, TimeoutSeconds: 300},
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"raw": resp.Content}
	if parsed := parseQA(resp.Content); parsed != nil {
		out["result"] = parsed
	}
	return out, nil
}

// Cover 封面配置。
type Cover struct {
	Title        string `json:"title"`
	OrgName      string `json:"org_name"`
	Subtitle     string `json:"subtitle"`
	DateText     string `json:"date_text"`
	AdvisorName  string `json:"advisor_name"`
	AdvisorPhone string `json:"advisor_phone"`
}

// SaveCover 保存封面。
func (s *Service) SaveCover(ctx context.Context, tenantID, id int64, cover Cover) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusGenerating {
		return fmt.Errorf("生成中不可编辑")
	}
	return s.store.SetCover(ctx, id, marshalJSON(cover))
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
// buildRenderInputs 汇总渲染所需输入（封面/章节/展台），生成正式 PDF 与试排共用。
func (s *Service) buildRenderInputs(ctx context.Context, tenantID int64, rep *Report) (Cover, map[string]string, ShowcaseSet, error) {
	tenant, err := s.store.Tenant(ctx, tenantID)
	if err != nil {
		return Cover{}, nil, ShowcaseSet{}, err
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
	var cover Cover
	_ = json.Unmarshal([]byte(rep.Cover), &cover)
	if cover.OrgName == "" {
		cover.OrgName = tenant.Name
	}
	snapshot := time.Now().Format("2006-01-02")
	var snapMeta map[string]any
	if json.Unmarshal([]byte(rep.DataSnapshot), &snapMeta) == nil {
		if v, ok := snapMeta["generated"].(string); ok && v != "" {
			snapshot = v
		}
	}
	if cover.AdvisorName == "" {
		cover.AdvisorName = advisorName
	}
	if cover.AdvisorPhone == "" {
		cover.AdvisorPhone = advisorPhone
	}
	if cover.DateText == "" {
		// 封面只写生成日期（不写统计周期）
		if t, err := time.Parse("2006-01-02 15:04", snapshot); err == nil {
			cover.DateText = fmt.Sprintf("%d年%d月%d日", t.Year(), int(t.Month()), t.Day())
		} else if t, err := time.Parse("2006-01-02", snapshot); err == nil {
			cover.DateText = fmt.Sprintf("%d年%d月%d日", t.Year(), int(t.Month()), t.Day())
		} else {
			cover.DateText = rep.CreatedAt.Format("2006年1月2日")
		}
	}
	// 三个体验段展台：渲染时从库中取勾选条目，逐字排版（不经过模型）
	from, to := rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02")
	var sc ShowcaseSet
	var selI []int64
	_ = json.Unmarshal([]byte(rep.SelectedInsights), &selI)
	if len(selI) > 0 {
		if cands, err := s.selector.Candidates(ctx, tenantID, from, to, selI); err == nil {
			set := map[int64]bool{}
			for _, id := range selI {
				set[id] = true
			}
			for _, c := range cands {
				if set[c.ID] {
					c.Selected = true
					sc.Insights = append(sc.Insights, c)
				}
			}
		}
	}
	var selC []string
	_ = json.Unmarshal([]byte(rep.SelectedCompliance), &selC)
	if len(selC) > 0 {
		if cands, err := s.selector.ComplianceCandidates(ctx, tenantID, from, to, selC); err == nil {
			set := map[string]bool{}
			for _, id := range selC {
				set[id] = true
			}
			for _, c := range cands {
				if set[c.ID] {
					c.Selected = true
					sc.Compliance = append(sc.Compliance, c)
				}
			}
		}
	}
	var selF []int64
	_ = json.Unmarshal([]byte(rep.SelectedFollowup), &selF)
	if len(selF) > 0 {
		if cands, err := s.selector.FollowupCandidates(ctx, tenantID, from, to, selF); err == nil {
			set := map[int64]bool{}
			for _, id := range selF {
				set[id] = true
			}
			for _, c := range cands {
				if set[c.ID] {
					c.Selected = true
					sc.Followup = append(sc.Followup, c)
				}
			}
		}
	}

	return cover, chapters, sc, nil
}

func (s *Service) Render(ctx context.Context, tenantID, id int64, operator *int64) (int64, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return 0, err
	}
	if rep.Status != StatusApproved && rep.Status != StatusRendered {
		return 0, fmt.Errorf("请先定稿再生成 PDF：当前状态 %s", rep.Status)
	}
	cover, chapters, sc, err := s.buildRenderInputs(ctx, tenantID, rep)
	if err != nil {
		return 0, err
	}
	pdf, err := s.renderer.Render(ctx, cover, chapters, sc)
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

// PreviewPDF 试排预览：按当前内容出 PDF，不定稿、不生成交付文档、不改状态。
func (s *Service) PreviewPDF(ctx context.Context, tenantID, id int64) ([]byte, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if rep.Status == StatusGenerating {
		return nil, fmt.Errorf("生成中不可试排")
	}
	cover, chapters, sc, err := s.buildRenderInputs(ctx, tenantID, rep)
	if err != nil {
		return nil, err
	}
	return s.renderer.Render(ctx, cover, chapters, sc)
}

// Fork 基于已出 PDF 的版本另存新版本（可编辑，旧版冻结）。
func (s *Service) Fork(ctx context.Context, tenantID, id int64) (int64, error) {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return 0, err
	}
	if rep.Status != StatusRendered && rep.Status != StatusApproved {
		return 0, fmt.Errorf("当前状态无需另存新版本：%s", rep.Status)
	}
	return s.store.CopyAsNewVersion(ctx, tenantID, id)
}

// Delete 删除报告（已出 PDF 的不允许删，保持交付可回查）。
func (s *Service) Delete(ctx context.Context, tenantID, id int64) error {
	rep, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if rep.Status == StatusRendered {
		return fmt.Errorf("已出 PDF 的报告不能删除")
	}
	return s.store.Delete(ctx, id)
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
	Title       string `json:"title"`
	Kind        string `json:"kind"`
	Judgment    string `json:"judgment"`
	Metric      string `json:"metric"`
	Evidence    string `json:"evidence"`
	Consequence string `json:"consequence"`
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
			Title       string `json:"title"`
			Kind        string `json:"kind"`
			Judgment    string `json:"judgment"`
			Metric      string `json:"metric"`
			Evidence    string `json:"evidence"`
			Consequence string `json:"consequence"`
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
		out = append(out, Issue{Title: f.Title, Kind: f.Kind, Judgment: f.Judgment, Metric: f.Metric, Evidence: f.Evidence, Consequence: f.Consequence})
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

// parseQA 解析质检 JSON（模型可能夹带说明文字，取第一个完整对象）。
// forceCaseTitle 保证案例章第一行是「### 案例X：<标题>」；没有标题就用首句兜底。
func forceCaseTitle(md, numCN string) string {
	lines := strings.Split(md, "\n")
	firstIdx := -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "<!--") {
			continue
		}
		firstIdx = i
		break
	}
	if firstIdx < 0 {
		return md
	}
	first := strings.TrimSpace(lines[firstIdx])
	if strings.HasPrefix(first, "### ") {
		return md
	}
	title := strings.TrimSpace(first)
	title = strings.TrimPrefix(title, "## ")
	title = strings.TrimPrefix(title, "# ")
	if strings.HasPrefix(title, "案例") {
		// 已是「案例一：…」这种纯文本标题，补上 ### 即可
		lines[firstIdx] = "### " + title
		return strings.Join(lines, "\n")
	}
	title = strings.TrimSuffix(title, "。")
	if r := []rune(title); len(r) > 22 {
		title = string(r[:22])
	}
	lines[firstIdx] = fmt.Sprintf("### 案例%s：%s\n\n%s", numCN, title, lines[firstIdx])
	return strings.Join(lines, "\n")
}

func parseQA(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		if i := strings.Index(raw, "\n"); i > 0 {
			raw = raw[i+1:]
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
	}
	// 优先找带 sentences 的 JSON 对象
	if i := strings.Index(raw, "{\n  \"sentences\""); i < 0 {
		i = strings.Index(raw, "{\"sentences\"")
		if i < 0 {
			i = strings.Index(raw, "\"sentences\"")
			if i >= 0 {
				i = strings.LastIndex(raw[:i], "{")
			}
		}
	}
	start := strings.Index(raw, "{")
	if start < 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw[start:]))
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil {
		return nil
	}
	if _, ok := parsed["sentences"]; ok {
		return parsed
	}
	// 新格式（只报问题）：unsourced/conflicts/violations/structure/fixes/summary
	for _, k := range []string{"unsourced", "conflicts", "violations", "structure", "fixes", "summary"} {
		if _, ok := parsed[k]; ok {
			return parsed
		}
	}
	return nil
}

// reusedQuote 找出本章是否复用了其它章节里出现过的长引语。
func reusedQuote(md string, chapters map[string]string) string {
	quotes := quotedPhrases(md)
	for _, q := range quotes {
		if len([]rune(q)) < 20 {
			continue
		}
		for _, prev := range chapters {
			if strings.Contains(prev, q) {
				return q
			}
		}
	}
	return ""
}

// quotedPhrases 抽出中文引号/英文引号内的短语。
func quotedPhrases(s string) []string {
	var out []string
	pairs := [][2]string{{"\"", "\""}, {"“", "”"}, {"「", "」"}}
	for _, p := range pairs {
		rest := s
		for {
			i := strings.Index(rest, p[0])
			if i < 0 {
				break
			}
			rest = rest[i+len(p[0]):]
			j := strings.Index(rest, p[1])
			if j < 0 {
				break
			}
			phrase := strings.TrimSpace(rest[:j])
			if phrase != "" {
				out = append(out, phrase)
			}
			rest = rest[j+len(p[1]):]
		}
	}
	return out
}

// pickRecordings 从 issue 证据里抽录音号，映射到对应段落。
func pickRecordings(evidence string, sections map[int64]string) []int64 {
	re := regexp.MustCompile(`录音\s*(\d{4,})`)
	var out []int64
	seen := map[int64]bool{}
	for _, m := range re.FindAllStringSubmatch(evidence, -1) {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err == nil && sections[id] != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// forceFindingTitle 用分配的标题替换模型自带标题，保证五个发现标题不同。
func forceFindingTitle(md, no, title string) string {
	lines := strings.Split(md, "\n")
	// 去掉开头的注释、空行、以及模型自写的标题（### 或加粗行）
	for len(lines) > 0 {
		t := strings.TrimSpace(lines[0])
		if t == "" || strings.HasPrefix(t, "<!--") || strings.HasPrefix(t, "#") ||
			(strings.HasPrefix(t, "**") && strings.HasSuffix(t, "**")) {
			lines = lines[1:]
			continue
		}
		break
	}
	head := fmt.Sprintf("### 发现%s：%s", no, title)
	return head + "\n\n" + strings.TrimSpace(strings.Join(lines, "\n"))
}

// sortedRecordingIDs 录音号升序。
func sortedRecordingIDs(sections map[int64]string) []int64 {
	ids := make([]int64, 0, len(sections))
	for id := range sections {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// resolveInsights 确定本期进入报告的灵感：勾选优先，空则初选前 5；返回 picked 与新素材包。
func (s *Service) resolveInsights(ctx context.Context, rep *Report, pack string) ([]InsightCandidate, string) {
	var sel []int64
	_ = json.Unmarshal([]byte(rep.SelectedInsights), &sel)
	if len(sel) == 0 {
		top, err := s.selector.TopIDs(ctx, rep.TenantID, rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02"), 5)
		if err == nil && len(top) > 0 {
			sel = top
			_ = s.store.SetSelectedInsights(ctx, rep.ID, sel)
		}
	}
	cands, err := s.selector.Candidates(ctx, rep.TenantID, rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02"), sel)
	if err != nil {
		return nil, pack
	}
	picked := make([]InsightCandidate, 0, len(sel))
	for _, c := range cands {
		for _, id := range sel {
			if c.ID == id {
				c.Selected = true
				picked = append(picked, c)
				break
			}
		}
	}
	if len(picked) > 0 {
		var b strings.Builder
		b.WriteString("\n## 入选灵感（展台条目，由系统排版；模型只可引用主题与结论，禁止复述或改写原话）\n\n")
		for i, c := range picked {
			fmt.Fprintf(&b, "%d. [%s｜%s] %s（价值：%s；理由：%s）\n   原话：「%s」\n   已写好的%s钩子：「%s」\n",
				i+1, c.Type, c.Topic, c.Value, c.Reasons, truncate(c.Quote, 120), c.HookKind, truncate(c.Hook, 120))
		}
		pack += b.String()
	}
	return picked, pack
}

// resolveCompliance 确定 3.2 入选条目：勾选优先，空则初选前 3；返回 picked 与新素材包。
func (s *Service) resolveCompliance(ctx context.Context, rep *Report, pack string) ([]ComplianceCandidate, string) {
	var sel []string
	_ = json.Unmarshal([]byte(rep.SelectedCompliance), &sel)
	from, to := rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02")
	cands, err := s.selector.ComplianceCandidates(ctx, rep.TenantID, from, to, sel)
	if err != nil {
		return nil, pack
	}
	if len(sel) == 0 {
		sel = sel[:0]
		for i := 0; i < len(cands) && i < 3; i++ {
			sel = append(sel, cands[i].ID)
		}
		_ = s.store.SetSelectedComplianceStrings(ctx, rep.ID, sel)
		for i := range cands {
			cands[i].Selected = false
		}
	}
	picked := make([]ComplianceCandidate, 0, len(sel))
	selSet := map[string]bool{}
	for _, id := range sel {
		selSet[id] = true
	}
	for _, c := range cands {
		if selSet[c.ID] {
			c.Selected = true
			picked = append(picked, c)
		}
	}
	if len(picked) > 0 {
		var b strings.Builder
		b.WriteString("\n## 入选合规条目（展台条目，由系统排版；模型只可引用风险类型与结论，禁止复述或改写原话）\n\n")
		for i, c := range picked {
			fmt.Fprintf(&b, "%d. [%s] 原话：「%s」\n", i+1, c.RiskLabel, truncate(c.Quote, 160))
		}
		pack += b.String()
	}
	return picked, pack
}

// resolveFollowup 确定 3.3 入选条目：勾选优先，空则初选前 3。
func (s *Service) resolveFollowup(ctx context.Context, rep *Report, pack string) ([]FollowupCandidate, string) {
	var sel []int64
	_ = json.Unmarshal([]byte(rep.SelectedFollowup), &sel)
	from, to := rep.PeriodFrom.Format("2006-01-02"), rep.PeriodTo.Format("2006-01-02")
	cands, err := s.selector.FollowupCandidates(ctx, rep.TenantID, from, to, sel)
	if err != nil {
		return nil, pack
	}
	if len(sel) == 0 {
		sel = sel[:0]
		for i := 0; i < len(cands) && i < 3; i++ {
			sel = append(sel, cands[i].ID)
		}
		_ = s.store.SetSelectedFollowup(ctx, rep.ID, sel)
	}
	picked := make([]FollowupCandidate, 0, len(sel))
	selSet := map[int64]bool{}
	for _, id := range sel {
		selSet[id] = true
	}
	for _, c := range cands {
		if selSet[c.ID] {
			c.Selected = true
			picked = append(picked, c)
		}
	}
	if len(picked) > 0 {
		var b strings.Builder
		b.WriteString("\n## 入选回访条目（展台条目，由系统排版；模型只可引用任务主题与结论，禁止复述或改写话术）\n\n")
		for i, c := range picked {
			fmt.Fprintf(&b, "%d. 「%s」：%s\n", i+1, c.Title, truncate(c.Script, 160))
		}
		pack += b.String()
	}
	return picked, pack
}
