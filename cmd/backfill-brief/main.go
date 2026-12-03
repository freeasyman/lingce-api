// Command backfill-brief 给生产选题补全简报（brief）。
// 读生产库中 brief IS NULL 的选题，用当前网关模型生成与选题生成同结构的简报，写回生产库。
//
// 用法：go run ./cmd/backfill-brief -config ./configs/dev.toml -dsn "postgres://..." -tenant 1 -limit 68
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5/pgxpool"
)

const briefSystem = `你是医疗内容策划专家。根据给定选题信息，补齐一份可执行的选题简报。
只返回一个 JSON 对象，不要解释、不要 markdown。

字段（全部必须出现，没内容写 null 或 []）：
goal（科普/品牌/医生IP/转化/GEO）
angle（切入角度，一句话）
facts[]（可用于正文的事实，只能来自给定信息，没有就 []）
quotes[]（医生原话 [{text,speaker}]，没有就 []）
audience（目标人群，具体到"哪类人看到会说这就是我"）
bias_risk（null 或 低/中/高）
core_claim（这篇的结论，一句话，不能空）
key_points[]（3-5 条分节要点）
golden_quote（可引用金句，没有写 ""）
expected_help{search[],cognition,conversion}
recommendation（为什么值得发，一句话）
suggested_forms[]（从 文章/图文/口播/分镜/朋友圈/海报 里选 1-2 个最合适的）
forbidden_claims[]（合规红线，2-4 条）
per_form_structure（按 suggested_forms 给骨架）：
  文章:{sections:[{title,point}]}
  图文:{cards:[{title,text}]}
  口播:{segments:[{role,text}]}
  分镜:{shots:[{visual,audio}]}
  朋友圈:{images:number,caption_points:[string]}
  海报:{headline,selling_points:[string],cta}`

type topicRow struct {
	ID          int64
	Title       string
	Description string
	Form        string
	Goal        string
	Help        string
}

func main() {
	cfgPath := flag.String("config", "./configs/dev.toml", "config path (读网关地址与密钥)")
	dsn := flag.String("dsn", os.Getenv("PROD_DSN"), "prod database dsn")
	tenant := flag.Int64("tenant", 1, "tenant id")
	limit := flag.Int("limit", 20, "how many topics")
	dry := flag.Bool("dry", false, "只打印不写库")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *dsn == "" {
		log.Fatal("dsn is required")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		log.Fatalf("prod db: %v", err)
	}
	defer pool.Close()

	llm := llmgateway.NewClient(cfg.External.LLMGatewayURL, cfg.External.LLMGatewayAPIKey)

	rows, err := pool.Query(ctx, `
		SELECT id, title, COALESCE(description,''), COALESCE(form,''), COALESCE(goal,''), COALESCE(expected_help,'{}'::jsonb)::text
		FROM content_topics
		WHERE tenant_id = $1 AND brief IS NULL
		ORDER BY id DESC LIMIT $2`, *tenant, *limit)
	if err != nil {
		log.Fatalf("query topics: %v", err)
	}
	var list []topicRow
	for rows.Next() {
		var r topicRow
		if err := rows.Scan(&r.ID, &r.Title, &r.Description, &r.Form, &r.Goal, &r.Help); err != nil {
			log.Fatalf("scan: %v", err)
		}
		list = append(list, r)
	}
	rows.Close()
	log.Printf("待补简报 %d 条", len(list))

	ok, fail := 0, 0
	for _, t := range list {
		user := fmt.Sprintf("选题标题：%s\n选题说明：%s\n形式：%s\n目标：%s\n预期帮助：%s",
			t.Title, t.Description, t.Form, t.Goal, t.Help)
		resp, err := llm.TextInference(ctx, llmgateway.TextInferenceRequest{
			TenantID: *tenant, CallerService: "lingce-api", CallerModule: "content_topic_backfill",
			FunctionType: "content_topic", Provider: "dashscope", ModelCode: "qwen3.8-flash",
			Messages: []llmgateway.Message{{Role: "system", Content: briefSystem}, {Role: "user", Content: user}},
			Params:   &llmgateway.Params{TimeoutSeconds: 180},
		})
		if err != nil {
			log.Printf("%d 生成失败: %v", t.ID, err)
			fail++
			continue
		}
		obj, err := extractJSON(resp.Content)
		if err != nil {
			log.Printf("%d JSON 解析失败: %v", t.ID, err)
			fail++
			continue
		}
		if _, okc := obj["core_claim"].(string); !okc || strings.TrimSpace(fmt.Sprint(obj["core_claim"])) == "" {
			obj["core_claim"] = t.Title
		}
		raw, _ := json.Marshal(obj)
		if *dry {
			log.Printf("%d 预览: %s", t.ID, string(raw)[:min(len(raw), 200)])
			ok++
			continue
		}
		if _, err := pool.Exec(ctx, `UPDATE content_topics SET brief = $2::jsonb WHERE id = $1 AND tenant_id = $3`, t.ID, string(raw), *tenant); err != nil {
			log.Printf("%d 写库失败: %v", t.ID, err)
			fail++
			continue
		}
		ok++
		log.Printf("%d 已补全", t.ID)
		time.Sleep(300 * time.Millisecond)
	}
	log.Printf("完成：成功 %d，失败 %d", ok, fail)
}

func extractJSON(s string) (map[string]any, error) {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return nil, fmt.Errorf("no json object")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(s[i:j+1]), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func min(a, b int) int { if a < b { return a }; return b }
