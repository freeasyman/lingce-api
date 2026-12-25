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
	"os"
	"time"
)

// Service 内容获客服务（新模型核心，旧内容中心代码已随 Phase 3 清理）。
type Service struct {
	store        *Store
	llmClient    *llmgateway.Client
	ossClient    *oss.Client
	searchAPIKey string

	// billing 是获客先锋（huoke）的计费能力，未接入时为 nil（旧部署/测试）。
	billing billingService
	// productActive 是「获客产品当前是否已购买（合同有效 + 额度行生效）」的单测注入点；
	// 生产环境走 contract.ProductActive（与产品入口/计费同一口径）。
	productActive func(ctx context.Context, tenantID int64, productCode string) (bool, error)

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

// RecoverStaleGeneration 清理残留的生成状态（进程被杀导致 goroutine 中断、
// defer 没跑到时，状态会永远停在 writing/running/redoing）。
//
// 2026-12-14 修复多实例缺陷：
//
//	原实现"见到状态非空就清"，任何进程启动都会清空全库正在生成的任务
//	（实测 09:36 一个临时实例启动，把正在出图的 content 265 状态清了，
//	 前端据此判失败，而图其实生成成功并已扣费）。
//	现在：只清"5 分钟没有任何更新"的记录 —— 生成中的任务每出一张图、每次重试
//	都会刷新 updated_at，正常任务不会被误清；真正被杀死的残留仍能自愈。
//
// 由 main 在启动时调用一次，并由定时器每分钟调用一次（见 StartGenerationReaper）。
const staleGenerationWindow = 10 * time.Minute

func (s *Service) RecoverStaleGeneration(ctx context.Context) (int64, error) {
	if s.store == nil || s.store.pool == nil {
		return 0, nil
	}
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
		  AND updated_at < now() - $1::interval
		RETURNING id`, staleGenerationWindow.String())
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
		slog.Warn("cleared stale generation status (no progress beyond window)",
			"window", staleGenerationWindow.String(), "content_ids", ids, "instance", instanceID())
	}
	return int64(len(ids)), nil
}

// StartGenerationReaper 每分钟清理一次超窗残留：不再依赖"进程启动"这个时机，
// 死掉的实例留下的状态也能在几分钟内自愈，而不是等 15 分钟的抢占窗口。
func (s *Service) StartGenerationReaper(ctx context.Context) {
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = s.RecoverStaleGeneration(ctx)
			}
		}
	}()
}

// instanceID 便于日志里区分实例（多实例/临时进程排查用）。
func instanceID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown-host"
	}
	return fmt.Sprintf("%s/%d", host, os.Getpid())
}
