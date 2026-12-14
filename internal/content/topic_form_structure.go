package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// 各形式的中文键（brief.per_form_structure 用中文键）
var formZhKey = map[string]string{
	"article":    "文章",
	"graphic":    "图文",
	"script":     "口播",
	"storyboard": "分镜",
	"moments":    "朋友圈",
	"poster":     "海报",
}

const formStructureSystem = `你是医疗内容策划专家。给已定选题补齐"某一个形式"的内容骨架。
只返回一个 JSON 对象，不要解释、不要 markdown。

按形式返回对应结构（只返回被要求的那一种键）：
文章: {"文章":{"sections":[{"title":"小标题","point":"这一节讲什么"}]}}
图文: {"图文":{"cards":[{"title":"卡片标题","text":"卡片正文要点"}]}}
口播: {"口播":{"segments":[{"role":"开头|正文|结尾","text":"这段怎么说"}]}}
分镜: {"分镜":{"shots":[{"visual":"画面：医生出镜/动作/场景/特写","audio":"台词或旁白"}]}}
朋友圈: {"朋友圈":{"images":3,"caption_points":["这张配图要表达什么"]}}
海报: {"海报":{"headline":"主标题","selling_points":["卖点1","卖点2"],"cta":"行动号召"}}

要求：只用简报里的 core_claim / angle / audience / facts / key_points，不编造新事实；
数量按形式的常规量（文章 3-5 节、图文 4-6 卡、口播 3-5 段、分镜 6-10 镜、朋友圈 3-6 张图、海报 3 个卖点）。`

// EnsureFormStructure 确保选题简报里有该形式的骨架；缺失时补一次并写回。
// 返回最终的骨架（可能来自已有数据，也可能是新补的）。
func (s *Service) EnsureFormStructure(ctx context.Context, tenantID, topicID int64, form string) (map[string]any, bool, error) {
	zh, ok := formZhKey[normalizeFormCode(form)]
	if !ok {
		return nil, false, fmt.Errorf("unsupported form: %s", form)
	}
	topic, err := s.store.getTopicV2(ctx, tenantID, topicID)
	if err != nil {
		return nil, false, err
	}
	if topic == nil {
		return nil, false, fmt.Errorf("topic %d not found", topicID)
	}
	var brief map[string]any
	if len(topic.Brief) > 0 {
		_ = json.Unmarshal(topic.Brief, &brief)
	}
	if brief == nil {
		brief = map[string]any{}
	}
	per, _ := brief["per_form_structure"].(map[string]any)
	if per == nil {
		per = map[string]any{}
	}
	if existing, ok := per[zh].(map[string]any); ok && len(existing) > 0 {
		return existing, false, nil
	}

	// 简报核心信息喂给模型，保证骨架有依据
	core, _ := json.Marshal(map[string]any{
		"title":            brief["title"],
		"core_claim":       brief["core_claim"],
		"angle":            brief["angle"],
		"audience":         brief["audience"],
		"facts":            brief["facts"],
		"key_points":       brief["key_points"],
		"golden_quote":     brief["golden_quote"],
		"forbidden_claims": brief["forbidden_claims"],
	})
	user := fmt.Sprintf("要补的形式：%s\n选题简报：%s", zh, string(core))

	selectedModel, err := s.resolveLLMModelConfig(ctx, tenantID, []string{"content_topic", "topic_generation", "chat"})
	if err != nil {
		return nil, false, fmt.Errorf("resolve llm config: %w", err)
	}
	resp, err := s.llmClient.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  contentCallerModule("topic_form_structure"),
		FunctionType:  selectedModel.FunctionType,
		Provider:      selectedModel.Provider,
		ModelCode:     selectedModel.ModelCode,
		Messages: []llmgateway.Message{
			{Role: "system", Content: formStructureSystem},
			{Role: "user", Content: user},
		},
		Params: &llmgateway.Params{TimeoutSeconds: 180},
	})
	if err != nil {
		return nil, false, fmt.Errorf("generate form structure: %w", err)
	}
	obj, err := extractJSONObject(resp.Content)
	if err != nil {
		return nil, false, err
	}
	got, _ := obj[zh].(map[string]any)
	if len(got) == 0 {
		got = obj
	}
	per[zh] = got
	brief["per_form_structure"] = per
	raw, _ := json.Marshal(brief)
	if err := s.store.updateTopicBrief(ctx, tenantID, topicID, raw); err != nil {
		return got, true, fmt.Errorf("update topic brief: %w", err)
	}
	return got, true, nil
}

// formStructureHint 简报缺骨架时给前端的提示（文案统一在这里）
func formStructureHint(form string) string {
	return strings.TrimSpace("选题简报里没有「" + formZhKey[normalizeFormCode(form)] + "」骨架，已按核心主张生成")
}
