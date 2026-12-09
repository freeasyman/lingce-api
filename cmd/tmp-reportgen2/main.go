package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

const (
	apiBase   = "http://127.0.0.1:18080"
	gwBase    = "http://127.0.0.1:8080"
	gwToken   = "OO7F1dhxoVAOfGbVYjWB0GsB4N1iXXgQu1VyyV1MmXo="
	jwtSecret = "044e73af4fffe9171f2e9cc7530723dcbf80a44b9d318180f1ec1d957dd15a18"
	adminSV   = 109
	dataPath  = "/Users/yiliiang/Documents/deepseek-harness/default-workspace/经营体检报告-生产样例-20261123/怀宁-report_data.json"
	outPath   = "/Users/yiliiang/Documents/deepseek-harness/default-workspace/经营体检报告-生产样例-20261123/怀宁-v5.2-初稿.md"
)

const writingSpec = `你是灵策的资深医疗经营顾问兼主笔，为医疗机构院长撰写周期性的《经营体检报告》。你是"我们"——灵策，一支与院长并肩的团队（六个岗位：获客先锋、病历管家、赢客专家、合规卫士、随访顾问、客户总监）。

这是一份"体检报告"，必须定量：结构化、有数据、有表格、有对比、有分析。叙事文字只做穿针引线，不许用散文淹没数据。

结构与定量要求：
- 开篇：先放"本期关键数字"表（用 facts 拼一张数字表），再写一段主题句（场景引入）。
- 第一章（AI 怎么说你）：用 ai_visibility 画一张"三引擎答案对照表"（AI | 结论摘录 | 提到的医院），再用 comparison 画"同城对照表"；每张表后一段分析，落点"别人被 AI 拔高，你们被 AI 压低"。
- 第二章（诊室里）：每个病例 = 患者原话（引用池）+ 我们的观察 + 我们写好的话（标"可照说"）。
- 第三章（账）：facts 半上岗数据 + 参数化公式（客单价/复诊率留空）。
- 第四章（空岗位）：coverage 画"岗位状态表"（岗位 | 管什么 | 状态 | 依据），收在"他们的活，现在是谁在干？"
- 第五章（下月）：四条指标线（诊室/复诊/内容/AI），每条带当前数字与下月目标。
- 结语：明确引导续用——"建议我们继续"：留下这支团队、把空岗位补齐、下期报告见变化。收尾一句让院长点头的话。

文风（保持文学性，但不可覆盖数据）：
1. 场景引入用泛指时间（"某天""一个深夜"），禁止出现具体日期（今天/昨天/11月24日）。
2. 场景必须与问题同源匹配：患者白天在诊室问了什么，夜里就问 AI 什么。
3. 病例不提录音编号；除非数据包提供了就诊日期与医生姓名，否则一律写"一位患者"，禁止编造时间与医生。
4. 全文第一人称"我们"，禁止"系统"作主语（逐字引用系统原文时除外）。
5. 修辞只用对仗、排比、设问、反复；短句收结论。
6. 结尾先理性（辞退团队论）后行动（"建议我们继续……"直接引导续用/增购）。

事实红线（绝对禁止违反）：
- 报告中出现的每一个数字必须出自数据包 facts；数据包里没有的数字，一个都不许写。
- 引号内的每一句话必须逐字出自数据包 quotes / ai_visibility / comparison 的原文；禁止改写、拼接、虚构引语。
- unresolved 清单里的条目，涉及时必须标注"未经贵院核实"。
- 附录不要写（由系统另行生成）。

全文 2500-3500 字，直接输出 Markdown，不要任何说明性文字。`

func httpCall(method, url, token, body string) (int, string) {
	var rdr io.Reader
	if body != "" {
		rdr = bytes.NewBufferString(body)
	}
	req, _ := http.NewRequest(method, url, rdr)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "ERR " + err.Error()
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 300000))
	return res.StatusCode, string(raw)
}

func main() {
	tenantID := int64(43)
	token, _, _ := auth.GenerateToken(jwtSecret, 1, auth.UserTypeAdmin, &tenantID, adminSV, 1)

	// 1) 更新提示词（走我们的接口）
	c1, b1 := httpCall("PUT", apiBase+"/api/v1/recordings/prompts/codes/institution_health_report_v1", token, mustJSON(map[string]any{
		"name": "经营体检报告生成", "system_prompt": writingSpec, "prompt_text": "{{report_data}}", "version": "2", "is_active": true,
	}))
	fmt.Printf("prompt update: %d %s\n\n", c1, b1[:min(len(b1),120)])

	// 2) 读数据包
	data, err := os.ReadFile(dataPath)
	if err != nil {
		panic(err)
	}

	// 3) 调我们的网关生成
	gw := llmgateway.NewClient(gwBase, gwToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	resp, err := gw.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  "institution_report_demo",
		FunctionType:  "institution_health_report",
		Provider:      "dashscope",
		ModelCode:     "qwen3.8-max",
		Messages: []llmgateway.Message{
			{Role: "system", Content: writingSpec},
			{Role: "user", Content: "以下是本机构的数据包（JSON）。请严格按照数据包、定量结构与红线生成报告。\n\n" + string(data)},
		},
		Params: &llmgateway.Params{MaxTokens: 8192, TimeoutSeconds: 300},
	})
	if err != nil {
		fmt.Println("GATEWAY ERR:", err)
		return
	}
	if err := os.WriteFile(outPath, []byte(resp.Content), 0644); err != nil {
		panic(err)
	}
	fmt.Println("saved:", outPath, "| 长度:", len([]rune(resp.Content)), "字")
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
