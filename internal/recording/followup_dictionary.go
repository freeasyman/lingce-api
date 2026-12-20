package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/followuppermission"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 随访意图 / 结果 / 原因 / 风险信号枚举字典。
// 约定：界面不得写死选项；写接口按字典校验（结果必须属于任务意图，未知值拒绝）。

type FollowupDictionaryItem struct {
	ID             int64  `json:"id"`
	TenantID       int64  `json:"tenant_id"`
	Kind           string `json:"kind"`
	Code           string `json:"code"`
	Label          string `json:"label"`
	IntentCode     string `json:"intent_code"`
	Outcome        string `json:"outcome,omitempty"`
	Level          string `json:"level,omitempty"`
	Specialty      string `json:"specialty,omitempty"`
	ExpectedResult string `json:"expected_result,omitempty"`
	BasisType      string `json:"basis_type,omitempty"`
	TypicalTrigger string `json:"typical_trigger,omitempty"`
	Sort           int    `json:"sort"`
	Active         bool   `json:"active"`
	Source         string `json:"source"`
}

var (
	dictionaryKinds     = map[string]bool{"intent": true, "result": true, "reason": true, "risk_signal": true, "situation": true}
	dictionaryOutcomes  = map[string]bool{"reached": true, "not_reached": true, "escalate": true, "unknown": true}
	dictionaryLevels    = map[string]bool{"red": true, "yellow": true, "none": true}
	dictionaryCodeRe    = regexp.MustCompile(`^[a-z][a-z0-9_]{1,47}$`)
	followupIntentCodes = []string{"revisit", "exam", "result", "medication", "observation", "preop", "question", "education", "care", "other"}
)

// loadFollowupDictionaries 读取「系统内置 + 本机构」字典；同 key（kind+intent+code）机构行覆盖内置行。
func (s *Store) loadFollowupDictionaries(ctx context.Context, tenantID int64, includeInactive bool) ([]FollowupDictionaryItem, error) {
	query := `
		SELECT id, tenant_id, kind, code, label, intent_code, outcome, level, specialty,
		       expected_result, basis_type, typical_trigger, sort, active
		FROM followup_dictionaries
		WHERE tenant_id IN (0, $1)
	`
	if !includeInactive {
		query += " AND active"
	}
	query += " ORDER BY kind, intent_code, sort, id"
	rows, err := s.pool.Query(ctx, query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []FollowupDictionaryItem{}
	index := map[string]int{}
	for rows.Next() {
		var item FollowupDictionaryItem
		if err := rows.Scan(&item.ID, &item.TenantID, &item.Kind, &item.Code, &item.Label, &item.IntentCode,
			&item.Outcome, &item.Level, &item.Specialty, &item.ExpectedResult, &item.BasisType, &item.TypicalTrigger, &item.Sort, &item.Active); err != nil {
			return nil, err
		}
		if item.TenantID == 0 {
			item.Source = "builtin"
		} else {
			item.Source = "custom"
		}
		key := item.Kind + "|" + item.IntentCode + "|" + item.Code
		if existing, ok := index[key]; ok {
			// 机构行覆盖内置行（查询按 tenant_id 升序，机构行在后）。
			items[existing] = item
		} else {
			index[key] = len(items)
			items = append(items, item)
		}
	}
	return items, rows.Err()
}

func (s *Store) lookupDictionaryOutcome(ctx context.Context, tenantID int64, intentCode, code string) (string, bool, error) {
	var outcome string
	err := s.pool.QueryRow(ctx, `
		SELECT outcome FROM followup_dictionaries
		WHERE kind = 'result' AND code = $3 AND active AND tenant_id IN (0, $1) AND intent_code = $2
		ORDER BY tenant_id DESC LIMIT 1
	`, tenantID, intentCode, code).Scan(&outcome)
	if err != nil {
		return "", false, nil
	}
	return outcome, true, nil
}

// ListFollowupDictionaries 返回枚举字典：kind 可筛选（intent/result/reason/risk_signal）；
// all=1 时包含停用项（配置页用，需管理权限）。
func (h *Handler) ListFollowupDictionaries(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	includeInactive := r.URL.Query().Get("all") == "1"
	if claims.UserType != auth.UserTypeAdmin {
		ability := followuppermission.AbilityTaskRead
		if includeInactive {
			ability = followuppermission.AbilityPermission
		}
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, ability); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	items, err := h.service.store.loadFollowupDictionaries(r.Context(), tenantID, includeInactive)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" {
		filtered := make([]FollowupDictionaryItem, 0, len(items))
		for _, item := range items {
			if item.Kind == kind {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	httputil.WriteSuccess(w, map[string]any{"items": items})
}

type dictionaryRequest struct {
	Kind           string `json:"kind"`
	Code           string `json:"code"`
	Label          string `json:"label"`
	IntentCode     string `json:"intent_code"`
	Outcome        string `json:"outcome"`
	Level          string `json:"level"`
	Specialty      string `json:"specialty"`
	ExpectedResult string `json:"expected_result"`
	BasisType      string `json:"basis_type"`
	TypicalTrigger string `json:"typical_trigger"`
	Sort           int    `json:"sort"`
	Active         *bool  `json:"active"`
}

func (h *Handler) requireDictionaryManager(w http.ResponseWriter, r *http.Request) (int64, *auth.Claims, bool) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return 0, nil, false
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return 0, nil, false
	}
	if claims.UserType != auth.UserTypeAdmin {
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityPermission); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return 0, nil, false
		}
	}
	return tenantID, claims, true
}

func (h *Handler) validateDictionaryRequest(ctx context.Context, tenantID int64, req *dictionaryRequest) error {
	req.Kind = strings.TrimSpace(req.Kind)
	req.Code = strings.TrimSpace(req.Code)
	req.Label = strings.TrimSpace(req.Label)
	req.IntentCode = strings.TrimSpace(req.IntentCode)
	req.Outcome = strings.TrimSpace(req.Outcome)
	req.Level = strings.TrimSpace(req.Level)
	req.Specialty = strings.TrimSpace(req.Specialty)
	if !dictionaryKinds[req.Kind] {
		return fmt.Errorf("无效的字典类型")
	}
	if !dictionaryCodeRe.MatchString(req.Code) {
		return fmt.Errorf("编码需为小写字母开头的字母数字下划线")
	}
	if req.Label == "" {
		return fmt.Errorf("名称不能为空")
	}
	switch req.Kind {
	case "intent":
		req.IntentCode = ""
		req.Outcome = ""
		req.Level = ""
	case "result":
		if req.IntentCode == "" {
			return fmt.Errorf("结果必须归属某个意图")
		}
		if !dictionaryOutcomes[req.Outcome] {
			return fmt.Errorf("结果需指定达成判定（reached / not_reached / escalate / unknown）")
		}
		req.Level = ""
	case "reason":
		req.Outcome = ""
		req.Level = ""
	case "risk_signal":
		req.IntentCode = ""
		if !dictionaryLevels[req.Level] {
			req.Level = "none"
		}
	case "situation":
		req.IntentCode = ""
		req.Outcome = ""
		req.Level = ""
	}
	// 归属意图必须存在。
	if req.IntentCode != "" {
		var exists bool
		if err := h.service.store.pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM followup_dictionaries
				WHERE kind = 'intent' AND code = $2 AND active AND tenant_id IN (0, $1)
			)
		`, tenantID, req.IntentCode).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("归属意图不存在")
		}
	}
	return nil
}

// CreateFollowupDictionary 新增 / 覆盖一条机构自定义枚举。
func (h *Handler) CreateFollowupDictionary(w http.ResponseWriter, r *http.Request) {
	tenantID, claims, ok := h.requireDictionaryManager(w, r)
	if !ok {
		return
	}
	var req dictionaryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if err := h.validateDictionaryRequest(r.Context(), tenantID, &req); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}
	var id int64
	if err := h.service.store.pool.QueryRow(r.Context(), `
		INSERT INTO followup_dictionaries(tenant_id, kind, intent_code, code, label, outcome, level, specialty, expected_result, basis_type, typical_trigger, sort, active, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW(), NOW())
		ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
		SET label = EXCLUDED.label, outcome = EXCLUDED.outcome, level = EXCLUDED.level, specialty = EXCLUDED.specialty,
		    expected_result = EXCLUDED.expected_result, basis_type = EXCLUDED.basis_type,
		    typical_trigger = EXCLUDED.typical_trigger, sort = EXCLUDED.sort, active = EXCLUDED.active, updated_at = NOW()
		RETURNING id
	`, tenantID, req.Kind, req.IntentCode, req.Code, req.Label, req.Outcome, req.Level, req.Specialty, req.ExpectedResult, req.BasisType, req.TypicalTrigger, req.Sort, active).Scan(&id); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "updated_by": claims.UserID})
}

// UpdateFollowupDictionary 停用 / 改名 / 调序；改内置项会生成本机构覆盖行。
func (h *Handler) UpdateFollowupDictionary(w http.ResponseWriter, r *http.Request) {
	tenantID, _, ok := h.requireDictionaryManager(w, r)
	if !ok {
		return
	}
	id, okID := parsePositiveID(r.PathValue("id"))
	if !okID {
		httputil.WriteBadRequest(w, "invalid dictionary id")
		return
	}
	var req struct {
		Label   *string `json:"label"`
		Active  *bool   `json:"active"`
		Sort    *int    `json:"sort"`
		Outcome *string `json:"outcome"`
		Level   *string `json:"level"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	var row FollowupDictionaryItem
	err := h.service.store.pool.QueryRow(r.Context(), `
		SELECT id, tenant_id, kind, code, label, intent_code, outcome, level, specialty,
		       expected_result, basis_type, typical_trigger, sort, active
		FROM followup_dictionaries
		WHERE id = $1 AND tenant_id IN (0, $2)
	`, id, tenantID).Scan(&row.ID, &row.TenantID, &row.Kind, &row.Code, &row.Label, &row.IntentCode,
		&row.Outcome, &row.Level, &row.Specialty, &row.ExpectedResult, &row.BasisType, &row.TypicalTrigger, &row.Sort, &row.Active)
	if err != nil {
		httputil.WriteNotFound(w, "dictionary item not found")
		return
	}
	label := row.Label
	if req.Label != nil && strings.TrimSpace(*req.Label) != "" {
		label = strings.TrimSpace(*req.Label)
	}
	active := row.Active
	if req.Active != nil {
		active = *req.Active
	}
	sortValue := row.Sort
	if req.Sort != nil {
		sortValue = *req.Sort
	}
	outcome := row.Outcome
	if req.Outcome != nil && row.Kind == "result" {
		if !dictionaryOutcomes[strings.TrimSpace(*req.Outcome)] {
			httputil.WriteBadRequest(w, "无效的达成判定")
			return
		}
		outcome = strings.TrimSpace(*req.Outcome)
	}
	level := row.Level
	if req.Level != nil && row.Kind == "risk_signal" {
		if !dictionaryLevels[strings.TrimSpace(*req.Level)] {
			httputil.WriteBadRequest(w, "无效的信号级别")
			return
		}
		level = strings.TrimSpace(*req.Level)
	}
	// 内置项修改 → 生成（或更新）本机构覆盖行。
	var newID int64
	if err := h.service.store.pool.QueryRow(r.Context(), `
		INSERT INTO followup_dictionaries(tenant_id, kind, intent_code, code, label, outcome, level, specialty, expected_result, basis_type, typical_trigger, sort, active, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW(), NOW())
		ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
		SET label = EXCLUDED.label, outcome = EXCLUDED.outcome, level = EXCLUDED.level, specialty = EXCLUDED.specialty, sort = EXCLUDED.sort, active = EXCLUDED.active, updated_at = NOW()
		RETURNING id
	`, tenantID, row.Kind, row.IntentCode, row.Code, label, outcome, level, row.Specialty, row.ExpectedResult, row.BasisType, row.TypicalTrigger, sortValue, active).Scan(&newID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": newID})
}

// inferFollowupIntent 从任务标题 / 目的推断意图（生成器未给出 intent_code 时的兜底）。
func inferFollowupIntent(title, purpose string) string {
	text := title + " " + purpose
	patterns := []struct {
		intent string
		regex  *regexp.Regexp
	}{
		{"preop", regexp.MustCompile(`(术前|手术)`)},
		{"revisit", regexp.MustCompile(`(复查|复诊)`)},
		{"observation", regexp.MustCompile(`(观察|恢复事项)`)},
		{"medication", regexp.MustCompile(`(用药|服药|降压药|吃药)`)},
		{"exam", regexp.MustCompile(`(检查|检验|抽血|胃镜)`)},
		{"result", regexp.MustCompile(`(结果|告知)`)},
		{"education", regexp.MustCompile(`(宣教|饮食|康复|注意)`)},
	}
	for _, item := range patterns {
		if item.regex.MatchString(text) {
			return item.intent
		}
	}
	return "other"
}

func isValidFollowupIntent(code string) bool {
	for _, value := range followupIntentCodes {
		if value == code {
			return true
		}
	}
	return false
}

var _ = strconv.Itoa
