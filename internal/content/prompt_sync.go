package content

import (
	"encoding/json"
	"regexp"
	"strings"
)

// promptTextSegmentRe 提示词里的「图上文字/画面文字/文字」段（到句号或分号为止）。
var promptTextSegmentRe = regexp.MustCompile(`(?:图上文字|画面文字|文字)[:：][^。；]*`)

// syncPromptText 把卡片当前标题/正文强制写回提示词的图上文字段。
// 这是"注入锁死"的服务端兜底：出图前保证提示词里的文字与字段一致，
// 其余提示词（风格/画面/配色段）原样保留。
func syncPromptText(prompt, cardTitle, cardBody string) string {
	parts := make([]string, 0, 2)
	if t := strings.TrimSpace(cardTitle); t != "" {
		parts = append(parts, t)
	}
	if b := strings.TrimSpace(cardBody); b != "" {
		parts = append(parts, b)
	}
	text := strings.Join(parts, "；")
	if text == "" {
		return prompt
	}
	base := strings.TrimSpace(prompt)
	if loc := promptTextSegmentRe.FindStringIndex(base); loc != nil {
		seg := base[loc[0]:loc[1]]
		label := "图上文字"
		if i := strings.IndexAny(seg, ":："); i >= 0 {
			label = seg[:i]
		}
		return base[:loc[0]] + label + "：" + text + base[loc[1]:]
	}
	if base == "" {
		return "图上文字：" + text
	}
	sep := ""
	if !strings.HasSuffix(base, "。") && !strings.HasSuffix(base, "；") {
		sep = "；"
	}
	return base + sep + "图上文字：" + text
}

// draftCardFields 从草稿 body（JSON 字符串）取第 idx 张卡的标题/正文；取不到返回空。
func draftCardFields(rawBody string, idx int) (string, string) {
	if strings.TrimSpace(rawBody) == "" {
		return "", ""
	}
	var d struct {
		Cards []struct {
			CardTitle string `json:"card_title"`
			Body      string `json:"body"`
		} `json:"cards"`
	}
	if err := json.Unmarshal([]byte(rawBody), &d); err != nil || idx < 0 || idx >= len(d.Cards) {
		return "", ""
	}
	return d.Cards[idx].CardTitle, d.Cards[idx].Body
}

// draftImagePrompts 从草稿里取全部卡片的 image_prompt（样式层不可用时的兜底）。
func draftImagePrompts(draft map[string]any) []string {
	raw, ok := draft["cards"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := m["image_prompt"].(string); ok {
			out = append(out, strings.TrimSpace(p))
		}
	}
	return out
}
