package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/jackc/pgx/v5"
)

// Service 内容获客服务（新模型核心，旧内容中心代码已随 Phase 3 清理）。
type Service struct {
	store        *Store
	llmClient    *llmgateway.Client
	ossClient    *oss.Client
	searchAPIKey string

	// billing 是获客先锋（huoke）的计费能力，未接入时为 nil（旧部署/测试）。
	billing billingService
	// lookupRecordingDuration 是录音时长查询的单测注入点，生产环境走 DB。
	lookupRecordingDuration func(ctx context.Context, tenantID, recordingID int64) (int64, error)

	// 出图样式功能开关：按机构白名单 + 全局全开/全关（见 style_engine.go）。
	styleTenantMu        sync.RWMutex
	styleAllEnabled      bool
	styleEnabledTenants  map[int64]bool
	styleDisabledTenants map[int64]bool
}

// SetSearchAPIKey 注入 DeepSeek 搜索 API key（供 AI 可见性取真实信源）。
func (s *Service) SetSearchAPIKey(key string) { s.searchAPIKey = key }

func NewService(store *Store, llmClient *llmgateway.Client, ossClient *oss.Client) *Service {
	return &Service{store: store, llmClient: llmClient, ossClient: ossClient}
}

type llmModelSelection struct {
	FunctionType string
	Provider     string
	ModelCode    string
	ModelParams  JSONObject
}

const aiBillingRuleVersionV1 = "v1"

func newBillingMetadata(domain, objectType string, objectID int64, subject, scene string, recordingIDs ...int64) *llmgateway.BillingMetadata {
	b := &llmgateway.BillingMetadata{
		BusinessDomain:     domain,
		BusinessObjectType: objectType,
		BusinessObjectID:   objectID,
		BillingSubject:     subject,
		BillingScene:       scene,
		BillingRuleVersion: aiBillingRuleVersionV1,
		CostLayer:          "product",
	}
	if len(recordingIDs) > 0 {
		b.RecordingID = recordingIDs[0]
	}
	return b
}

func contentCallerModule(subject string) string {
	switch strings.TrimSpace(subject) {
	case "topic_generation":
		return "content.topic_generation"
	case "content_generation":
		return "content.content_generation"
	case "graphic_note_repair":
		return "content.graphic_note_repair"
	default:
		return "content"
	}
}

func (s *Service) resolveLLMModelConfig(ctx context.Context, tenantID int64, functionTypeCandidates []string) (*llmModelSelection, error) {
	if len(functionTypeCandidates) == 0 {
		return nil, fmt.Errorf("function type candidates are required")
	}
	for _, functionType := range functionTypeCandidates {
		functionType = strings.TrimSpace(functionType)
		if functionType == "" {
			continue
		}
		query := `
			SELECT
				COALESCE(function_type, ''),
				COALESCE(provider, ''),
				COALESCE(model_code, ''),
				COALESCE(model_params, extra_params, '{}'::json)
			FROM llm_model_configs
			WHERE deleted_at IS NULL
			  AND COALESCE(is_active, true) = true
			  AND function_type = $1
			  AND tenant_id IN ($2, 0)
			ORDER BY
			  CASE WHEN tenant_id = $2 THEN 0 ELSE 1 END,
			  CASE WHEN COALESCE(is_default, false) THEN 0 ELSE 1 END,
			  updated_at DESC,
			  id DESC
			LIMIT 1
		`

		selection := &llmModelSelection{}
		if err := s.store.pool.QueryRow(ctx, query, functionType, tenantID).Scan(
			&selection.FunctionType,
			&selection.Provider,
			&selection.ModelCode,
			&selection.ModelParams,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("query llm config failed for function_type=%s: %w", functionType, err)
		}
		if strings.TrimSpace(selection.ModelCode) == "" {
			continue
		}
		if strings.TrimSpace(selection.FunctionType) == "" {
			selection.FunctionType = functionType
		}
		return selection, nil
	}
	return nil, fmt.Errorf("no active llm config found for tenant=%d candidates=%v", tenantID, functionTypeCandidates)
}

func applyModelParamsToLLMRequest(req *llmgateway.TextInferenceRequest, modelParams JSONObject) {
	if req == nil || len(modelParams) == 0 {
		return
	}
	if req.Params == nil {
		req.Params = &llmgateway.Params{}
	}
	if value, ok := modelParams["temperature"]; ok {
		if v, ok := toFloat64(value); ok {
			req.Params.Temperature = v
		}
	}
	if value, ok := modelParams["max_tokens"]; ok {
		if v, ok := toInt(value); ok && v > 0 {
			req.Params.MaxTokens = v
		}
	}
	if value, ok := modelParams["timeout_seconds"]; ok {
		if v, ok := toInt(value); ok && v > 0 {
			req.Params.TimeoutSeconds = v
		}
	}
	if value, ok := modelParams["response_format"]; ok {
		if v, ok := value.(string); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				req.Params.ResponseFormat = v
			}
		}
	}
}

func toFloat64(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func toInt(value interface{}) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case int32:
		return int(v), true
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	case json.Number:
		i, err := v.Int64()
		if err == nil {
			return int(i), true
		}
		f, ferr := v.Float64()
		if ferr != nil {
			return 0, false
		}
		return int(f), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

// RecoverStaleGeneration 进程启动时清理残留的生成状态（进程被杀导致 goroutine 中断、
// defer 没跑到时，状态会永远停在 writing/running/redoing）。
// 单实例部署下安全；多实例部署需改成按 owner/心跳判定。
func (s *Service) RecoverStaleGeneration(ctx context.Context) (int64, error) {
	if s.store == nil || s.store.pool == nil {
		return 0, nil
	}
	// 回传被清理的内容 id，启动日志里能看到"重启打断了哪些生成"，便于事后补图
	// 同时给草稿打一个"上次生成被中断"的标记：前端加载时能明确告诉用户
	// "这张没生成出来，请重试"，而不是静默停在旧图上。
	rows, err := s.store.pool.Query(ctx, `
		UPDATE content_items
		SET generation_status = '',
		    generation_shot_index = -1,
		    body = CASE
		             WHEN COALESCE(body, '') = '' THEN body
		             ELSE (body::jsonb || jsonb_build_object('generation_interrupted', true))::text
		           END,
		    updated_at = now()
		WHERE COALESCE(generation_status, '') <> ''
		RETURNING id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		slog.Warn("cleared stale generation status (process restart interrupted these jobs)",
			"content_ids", ids)
	}
	return int64(len(ids)), nil
}
