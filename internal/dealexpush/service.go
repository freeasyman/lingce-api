package dealexpush

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrShortLinkNotFound = errors.New("short link not found")
	ErrShortLinkExpired  = errors.New("short link expired")
)

// ShortLinkTTL 短链有效期：7 天。
const ShortLinkTTL = 7 * 24 * time.Hour

type Service struct {
	pool    *pgxpool.Pool
	cfg     config.DealPushConfig
	log     *slog.Logger
	sender  TemplateSender
	devices PushDeviceStore
	expo    ExpoSender

	// 邮件提醒（与短信/Expo 状态解耦）：enabled=false 不发信；开启后按 dry_run/白名单投递。
	emailCfg   config.DealEmailConfig
	ticketCfg  config.TicketNotifyConfig
	mailer     EmailMailer
	emailStore EmailStore
}

func NewService(pool *pgxpool.Pool, cfg config.DealPushConfig, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		pool:    pool,
		cfg:     cfg,
		log:     log,
		devices: newPostgresPushDeviceStore(pool),
		expo:    NewExpoClient(cfg.ExpoAccessToken, log),
	}
}

// NewServiceWithEmail 构建带邮件提醒的服务：SMTP 参数留空时回退 external.ticket_notify。
func NewServiceWithEmail(pool *pgxpool.Pool, pushCfg config.DealPushConfig, emailCfg config.DealEmailConfig, ticketCfg config.TicketNotifyConfig, log *slog.Logger) *Service {
	service := NewService(pool, pushCfg, log)
	service.ConfigureEmail(emailCfg, ticketCfg)
	return service
}

// ConfigureEmail 解析 SMTP 凭据并挂载真实发送器；密码只保存在内存，不写日志。
func (s *Service) ConfigureEmail(cfg config.DealEmailConfig, fallback config.TicketNotifyConfig) {
	if s == nil {
		return
	}
	s.emailCfg = cfg
	s.ticketCfg = fallback
	s.emailStore = newPGEmailStore(s.pool)

	smtpCfg := ResolveSMTPConfig(cfg, fallback)
	s.mailer = NewSMTPMailer(smtpCfg)
	if cfg.Enabled && s.mailer == nil && s.log != nil {
		s.log.Warn("deal email enabled but smtp is not configured; deliveries will be recorded as failed",
			"missing", missingSMTPConfigFields(cfg, fallback))
	}
}

// SetExpoSender 注入 Expo 发送器（单测用 fake；未注入时使用真实 HTTP 客户端）。
func (s *Service) SetExpoSender(sender ExpoSender) {
	if s != nil {
		s.expo = sender
	}
}

// SetPushDeviceStore 注入设备存储（单测用 fake；未注入时使用 Postgres）。
func (s *Service) SetPushDeviceStore(store PushDeviceStore) {
	if s != nil {
		s.devices = store
	}
}

// PushEvent 是一次推送事件（短信 status 与 Expo expo_status 分开记录）。
type PushEvent struct {
	ID                  int64           `json:"id"`
	TenantID            int64           `json:"tenant_id"`
	RecordingID         int64           `json:"recording_id"`
	AnalysisVersion     string          `json:"analysis_version"`
	RecipientEmployeeID int64           `json:"recipient_employee_id"`
	Channel             string          `json:"channel"`
	TemplateCode        string          `json:"template_code"`
	ShortCode           string          `json:"short_code"`
	Payload             json.RawMessage `json:"payload"`
	Status              string          `json:"status"`
	Error               string          `json:"error"`
	ExpoStatus          string          `json:"expo_status"`
	ExpoError           string          `json:"expo_error"`
	CreatedAt           time.Time       `json:"created_at"`
	SentAt              *time.Time      `json:"sent_at,omitempty"`
	ReadAt              *time.Time      `json:"read_at,omitempty"`
	HandledAt           *time.Time      `json:"handled_at,omitempty"`
	ExpoSentAt          *time.Time      `json:"expo_sent_at,omitempty"`
}

type ResolvedLink struct {
	Code        string
	TenantID    int64
	RecordingID int64
	EmployeeID  int64
	ExpiresAt   time.Time
}

// CreateForAnalysis 在分析保存成功后生成推送事件。
// 短信按 cfg.Enabled && !cfg.IsDryRun() 决定是否真实发送；Expo App 推送在事件生成后
// 立即按设备 token 发送，失败只记录，不影响分析结果。
func (s *Service) CreateForAnalysis(ctx context.Context, tenantID, recordingID int64, analysisVersion string) error {
	if tenantID <= 0 || recordingID <= 0 {
		return fmt.Errorf("tenant_id and recording_id are required")
	}
	version := strings.TrimSpace(analysisVersion)
	if version == "" {
		version = "v0.17"
	}

	// 只按录音分析已有字段判断，不取拿不到的信息。
	analysis, err := s.loadAnalysis(ctx, tenantID, recordingID)
	if err != nil {
		return err
	}
	dealStatus, _ := analysis["deal_status"].(string)
	salesTasks, ok := analysis["sales_tasks"].([]any)
	hasTasks := ok && len(salesTasks) > 0
	signalLevel := ""
	if signal, ok := analysis["manager_signal"].(map[string]any); ok {
		signalLevel, _ = signal["level"].(string)
	}

	var employeeID int64
	var customerName, gender string
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(r.employee_id, 0), COALESCE(c.name, ''), COALESCE(c.gender, '')
		FROM recordings r
		LEFT JOIN customers c ON c.id = r.customer_id
		WHERE r.id = $1 AND r.tenant_id = $2 AND r.deleted_at IS NULL
	`, recordingID, tenantID).Scan(&employeeID, &customerName, &gender)
	if err != nil {
		return fmt.Errorf("load recording for push: %w", err)
	}
	if employeeID <= 0 {
		return fmt.Errorf("recording has no consultant, skip push")
	}
	name := salutationFor(customerName, gender)
	pushName := pushSalutation(customerName, gender)

	// 1. 咨询师事件：sales_tasks 非空且不是明确拒绝。
	if hasTasks && dealStatus != "明确拒绝" {
		if err := s.createEvent(ctx, tenantID, recordingID, version, employeeID, "consultant", name, pushName, nil); err != nil {
			return err
		}
	} else {
		s.log.Info("push: consultant event skipped",
			"recording_id", recordingID, "deal_status", dealStatus, "tasks", len(salesTasks))
	}

	// 2. 负责人事件：manager_signal.level == '紧要' 且 sales_tasks 非空；与咨询师事件同时生成（无定时器）。
	if hasTasks && signalLevel == "紧要" {
		var adminID int64
		if err := s.pool.QueryRow(ctx, `
			SELECT e.id FROM employees e
			WHERE e.tenant_id = $1 AND e.deleted_at IS NULL
			  AND (
			      COALESCE(e.is_admin, FALSE)
			      OR COALESCE(e.is_primary, FALSE)
			      OR lower(trim(COALESCE(e.role, ''))) = 'admin'
			      OR EXISTS (
			          SELECT 1 FROM institution_employee_roles ier
			          WHERE ier.employee_id = e.id AND ier.tenant_id = e.tenant_id
			            AND lower(trim(COALESCE(ier.role_code, ''))) = 'admin'
			      )
			  )
			ORDER BY COALESCE(e.is_primary, FALSE) DESC, e.id LIMIT 1
		`, tenantID).Scan(&adminID); err == nil && adminID > 0 {
			if err := s.createEvent(ctx, tenantID, recordingID, version, adminID, "manager", name, pushName, map[string]any{"reason": "manager_signal"}); err != nil {
				return err
			}
			// 同步 upsert 介入信号（Web 工作台与 H5 共用数据源）。
			if err := s.upsertInterventionSignal(ctx, tenantID, recordingID, version, adminID, analysis, name); err != nil {
				s.log.Warn("upsert intervention signal failed", "recording_id", recordingID, "error", err)
			}
		} else {
			s.log.Info("push: manager recipient not found, skip", "recording_id", recordingID)
		}
	} else {
		s.log.Info("push: manager event skipped",
			"recording_id", recordingID, "signal_level", signalLevel, "tasks", len(salesTasks))
	}
	return nil
}

// upsertInterventionSignal 在负责人事件生成时同步 upsert 介入信号（幂等，已处理状态保留）。
// short_code 优先复用现有负责人事件短链，没有则生成一条。
func (s *Service) upsertInterventionSignal(ctx context.Context, tenantID, recordingID int64, analysisVersion string, managerID int64, analysis map[string]any, customerName string) error {
	var consultantID int64
	_ = s.pool.QueryRow(ctx, `
		SELECT COALESCE(employee_id, 0) FROM recordings WHERE id = $1 AND tenant_id = $2
	`, recordingID, tenantID).Scan(&consultantID)

	shortCode := ""
	_ = s.pool.QueryRow(ctx, `
		SELECT short_code FROM deal_push_events
		WHERE tenant_id = $1 AND recording_id = $2 AND analysis_version = $3
		  AND payload->>'recipient_role' = 'manager'
		ORDER BY id DESC LIMIT 1
	`, tenantID, recordingID, analysisVersion).Scan(&shortCode)
	if shortCode == "" {
		if code, err := s.createShortLink(ctx, tenantID, recordingID, managerID); err == nil {
			shortCode = code
		}
	}

	signal, _ := analysis["manager_signal"].(map[string]any)
	level, _ := signal["level"].(string)
	reason, _ := signal["reason"].(string)
	action, _ := signal["action"].(string)
	evidence, _ := analysis["killer_evidence"].(string)
	project := ""
	if intent, ok := analysis["intent_project"].(map[string]any); ok {
		project, _ = intent["name"].(string)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO deal_intervention_signals
		  (tenant_id, recording_id, analysis_version, consultant_employee_id, manager_employee_id,
		   level, reason, action, evidence, customer_name, project_name, status, short_code)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'pending',$12)
		ON CONFLICT (tenant_id, recording_id, analysis_version) DO NOTHING
	`, tenantID, recordingID, analysisVersion, consultantID, managerID,
		level, reason, action, evidence, customerName, project, shortCode)
	if err != nil {
		return fmt.Errorf("upsert intervention signal: %w", err)
	}
	s.log.Info("intervention signal upserted", "recording_id", recordingID, "level", level, "short_code", shortCode)
	return nil
}

// BackfillInterventionSignals 回填存量介入信号：最新 v0.17 分析中
// manager_signal.level='紧要' 且 sales_tasks 非空、且尚无信号行的记录。
func (s *Service) BackfillInterventionSignals(ctx context.Context, tenantID int64) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.recording_id, a.prompt_version, COALESCE(a.analysis, '{}'::jsonb), COALESCE(c.name, '')
		FROM consultation_analyses a
		LEFT JOIN recordings r ON r.id = a.recording_id AND r.tenant_id = a.tenant_id
		LEFT JOIN customers c ON c.id = r.customer_id
		WHERE a.tenant_id = $1 AND a.status = 'analyzed'
		  AND a.analysis->'manager_signal'->>'level' = '紧要'
		  AND jsonb_array_length(COALESCE(a.analysis->'sales_tasks', '[]'::jsonb)) > 0
		  AND NOT EXISTS (
		    SELECT 1 FROM deal_intervention_signals sig
		    WHERE sig.tenant_id = a.tenant_id AND sig.recording_id = a.recording_id
		      AND sig.analysis_version = a.prompt_version
		  )
	`, tenantID)
	if err != nil {
		return 0, fmt.Errorf("query intervention backfill: %w", err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var recordingID int64
		var version, customerName string
		var raw []byte
		if err := rows.Scan(&recordingID, &version, &raw, &customerName); err != nil {
			return count, fmt.Errorf("scan intervention backfill: %w", err)
		}
		var analysis map[string]any
		if err := json.Unmarshal(raw, &analysis); err != nil {
			continue
		}
		var adminID int64
		if err := s.pool.QueryRow(ctx, `
			SELECT e.id FROM employees e
			WHERE e.tenant_id = $1 AND e.deleted_at IS NULL
			  AND (
			      COALESCE(e.is_admin, FALSE)
			      OR COALESCE(e.is_primary, FALSE)
			      OR lower(trim(COALESCE(e.role, ''))) = 'admin'
			      OR EXISTS (
			          SELECT 1 FROM institution_employee_roles ier
			          WHERE ier.employee_id = e.id AND ier.tenant_id = e.tenant_id
			            AND lower(trim(COALESCE(ier.role_code, ''))) = 'admin'
			      )
			  )
			ORDER BY COALESCE(e.is_primary, FALSE) DESC, e.id LIMIT 1
		`, tenantID).Scan(&adminID); err != nil || adminID <= 0 {
			continue
		}
		if err := s.upsertInterventionSignal(ctx, tenantID, recordingID, version, adminID, analysis, customerName); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}

// loadAnalysis 读取录音最新的已分析结果（v0.16 JSON）。
func (s *Service) loadAnalysis(ctx context.Context, tenantID, recordingID int64) (map[string]any, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(analysis::text, 'null')
		FROM consultation_analyses
		WHERE tenant_id = $1 AND recording_id = $2 AND status = 'analyzed'
	`, tenantID, recordingID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("consultation analysis not found")
	}
	if err != nil {
		return nil, fmt.Errorf("load consultation analysis: %w", err)
	}
	var analysis map[string]any
	if err := json.Unmarshal(raw, &analysis); err != nil {
		return nil, fmt.Errorf("decode consultation analysis: %w", err)
	}
	return analysis, nil
}

// createEvent 幂等生成一条推送事件：同一 recording+version+recipient 不重复生成，短链各自独立。
// 事件插入后触发邮件提醒；短信仍按 enabled/dry_run/白名单决定。
func (s *Service) createEvent(ctx context.Context, tenantID, recordingID int64, version string, recipient int64, recipientRole, customerName, pushName string, extra map[string]any) error {
	channel := "sms"
	template := s.cfg.SMSTemplateConsultant
	if recipientRole == "manager" {
		template = s.cfg.SMSTemplateManager
	}
	if strings.TrimSpace(template) == "" {
		template = s.cfg.SMSTemplateFallback
	}

	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM deal_push_events
		              WHERE tenant_id=$1 AND recording_id=$2 AND analysis_version=$3 AND recipient_employee_id=$4)
	`, tenantID, recordingID, version, recipient).Scan(&exists); err != nil {
		return fmt.Errorf("check push event exists: %w", err)
	}
	if exists {
		s.log.Info("push: event already exists, skip",
			"recording_id", recordingID, "recipient", recipient, "recipient_role", recipientRole)
		return nil
	}

	code, err := s.createShortLink(ctx, tenantID, recordingID, recipient)
	if err != nil {
		return fmt.Errorf("create short link: %w", err)
	}
	payload := map[string]any{
		"name":           customerName,
		"code":           code,
		"link":           s.shortURL(code),
		"template":       template,
		"sign":           s.cfg.SMSSignName,
		"recipient_role": recipientRole,
	}
	for key, value := range extra {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var eventID int64
	err = s.pool.QueryRow(ctx, `
		INSERT INTO deal_push_events
		  (tenant_id, recording_id, analysis_version, recipient_employee_id, channel, template_code, short_code, payload, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,'dry_run')
		ON CONFLICT (tenant_id, recording_id, analysis_version, recipient_employee_id) DO NOTHING
		RETURNING id
	`, tenantID, recordingID, version, recipient, channel, template, code, string(raw)).Scan(&eventID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.log.Info("push: event already exists (insert race), skip",
				"recording_id", recordingID, "recipient", recipient)
			return nil
		}
		return fmt.Errorf("insert push event: %w", err)
	}

	// 事件生成后触发邮件提醒；短信保持 enabled=false/dry_run=true 的干跑链路。
	// 不再调用 Expo Push（设备 token / App 推送链路保留代码，但不在事件生成时触发）。
	s.sendEmailForEvent(ctx, eventID)

	// 短信按开关决定是否真实发送（enabled && !dry_run && 白名单内）；否则保持 dry_run。
	s.tryAutoSend(ctx, eventID, recipient)

	s.log.Info("push event created",
		"tenant_id", tenantID,
		"recording_id", recordingID,
		"analysis_version", version,
		"recipient", recipient,
		"recipient_role", recipientRole,
		"channel", channel,
		"template", template,
		"short_code", code,
		"link", s.shortURL(code),
		"name", customerName,
	)
	return nil
}

// shortURL 拼接完整短链地址。
func (s *Service) shortURL(code string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.ShortLinkBase), "/")
	if base == "" {
		base = "https://khgl.xyz/s"
	}
	return base + "/" + code
}

// createShortLink 生成 8 位短链码（首位英文，其余字母数字）并写入 deal_short_links；撞码自动重试。
func (s *Service) createShortLink(ctx context.Context, tenantID, recordingID, employeeID int64) (string, error) {
	for attempt := 0; attempt < 6; attempt++ {
		code := newShortCode()
		_, err := s.pool.Exec(ctx, `
			INSERT INTO deal_short_links (code, tenant_id, recording_id, employee_id, expires_at)
			VALUES ($1,$2,$3,$4,$5)
		`, code, tenantID, recordingID, employeeID, time.Now().Add(ShortLinkTTL))
		if err == nil {
			return code, nil
		}
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			continue
		}
		return "", fmt.Errorf("insert short link: %w", err)
	}
	return "", fmt.Errorf("short code collision after retries")
}

var shortCodeFirst = []byte("ABCDEFGHJKLMNPQRSTUVWXYZ")
var shortCodeRest = []byte("ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789")

func newShortCode() string {
	buf := make([]byte, 8)
	first := make([]byte, 1)
	if _, err := rand.Read(first); err == nil {
		buf[0] = shortCodeFirst[int(first[0])%len(shortCodeFirst)]
	} else {
		buf[0] = 'A'
	}
	rest := make([]byte, 7)
	if _, err := rand.Read(rest); err != nil {
		for i := range rest {
			rest[i] = '0'
		}
	}
	for i := 0; i < 7; i++ {
		buf[i+1] = shortCodeRest[int(rest[i])%len(shortCodeRest)]
	}
	return string(buf)
}

// salutationFor 生成称呼：姓名 ≤5 字直接使用；否则取姓 + 女士/先生。
func salutationFor(name, gender string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "客户"
	}
	runes := []rune(name)
	if len(runes) <= 5 {
		return name
	}
	suffix := "先生"
	lower := strings.ToLower(strings.TrimSpace(gender))
	if strings.Contains(lower, "女") || strings.Contains(lower, "female") || strings.Contains(lower, "f") {
		suffix = "女士"
	}
	return string(runes[0]) + suffix
}

// ResolveShortLink 校验短链存在且未过期；不存在返回 ErrShortLinkNotFound，过期返回 ErrShortLinkExpired。
func (s *Service) ResolveShortLink(ctx context.Context, code string) (*ResolvedLink, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, ErrShortLinkNotFound
	}
	var item ResolvedLink
	err := s.pool.QueryRow(ctx, `
		SELECT code, tenant_id, recording_id, employee_id, expires_at
		FROM deal_short_links WHERE code = $1
	`, code).Scan(&item.Code, &item.TenantID, &item.RecordingID, &item.EmployeeID, &item.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrShortLinkNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resolve short link: %w", err)
	}
	if time.Now().After(item.ExpiresAt) {
		return nil, ErrShortLinkExpired
	}
	return &item, nil
}

// ListEvents 返回租户推送事件（管理员只读，供验收）；recordingID>0 时按录音过滤。
func (s *Service) ListEvents(ctx context.Context, tenantID, recordingID int64) ([]*PushEvent, error) {
	query := `
		SELECT id, tenant_id, recording_id, analysis_version, recipient_employee_id,
		       channel, template_code, short_code, payload, status, error,
		       expo_status, expo_error, created_at, sent_at, read_at, handled_at, expo_sent_at
		FROM deal_push_events
		WHERE tenant_id = $1`
	args := []any{tenantID}
	if recordingID > 0 {
		args = append(args, recordingID)
		query += fmt.Sprintf(" AND recording_id = $%d", len(args))
	}
	query += " ORDER BY id DESC LIMIT 100"
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list push events: %w", err)
	}
	defer rows.Close()
	items := make([]*PushEvent, 0)
	for rows.Next() {
		var item PushEvent
		if err := rows.Scan(&item.ID, &item.TenantID, &item.RecordingID, &item.AnalysisVersion, &item.RecipientEmployeeID,
			&item.Channel, &item.TemplateCode, &item.ShortCode, &item.Payload, &item.Status, &item.Error,
			&item.ExpoStatus, &item.ExpoError, &item.CreatedAt, &item.SentAt, &item.ReadAt, &item.HandledAt, &item.ExpoSentAt); err != nil {
			return nil, fmt.Errorf("scan push event: %w", err)
		}
		items = append(items, &item)
	}
	return items, rows.Err()
}

// EmployeeIsManager 判断员工是否为负责人角色（决定短链落到咨询师页还是负责人介入页）。
func (s *Service) EmployeeIsManager(ctx context.Context, employeeID int64) bool {
	var role string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(role, '') FROM employees WHERE id = $1`, employeeID).Scan(&role); err != nil {
		return false
	}
	switch role {
	case "admin", "manager", "operating_manager":
		return true
	default:
		return false
	}
}
