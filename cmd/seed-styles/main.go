// Command seed-styles 把一批选定的 handraw 画风导入全局样式目录：
// 上传样张到 OSS（content/style-samples/），再写入 content_style_templates。
//
// 用法：go run ./cmd/seed-styles -config ./configs/dev.toml -in /tmp/styles.json
// 输入 JSON：[{code,name,name_en,traits,image(path 或 data URL)}]
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/jackc/pgx/v5/pgxpool"
)

type item struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	NameEN string `json:"name_en"`
	Traits string `json:"traits"`
	Image  string `json:"image"`
	// 版式专用：prompt 写版式要素，scenes 为适用场景数（默认 1）
	Prompt string `json:"prompt"`
	Family string `json:"family"`
	Scenes int    `json:"scenes"`
}

func main() {
	cfgPath := flag.String("config", "./configs/dev.toml", "config path")
	inPath := flag.String("in", "", "input json")
	kind := flag.String("type", "style", "style or layout")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	raw, err := os.ReadFile(*inPath)
	if err != nil {
		log.Fatalf("read input: %v", err)
	}
	var items []item
	if err := json.Unmarshal(raw, &items); err != nil {
		log.Fatalf("parse input: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	ossClient, err := oss.NewClient(cfg.Aliyun.OSSEndpoint, cfg.Aliyun.AccessKeyID, cfg.Aliyun.AccessKeySecret, cfg.Aliyun.OSSBucket, cfg.Aliyun.OSSPublicBaseURL)
	if err != nil {
		log.Fatalf("oss: %v", err)
	}
	pool, err := pgxpool.New(ctx, cfg.Database.DSN())
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()

	for _, it := range items {
		data, err := loadImage(it.Image)
		if err != nil {
			log.Printf("%s: image: %v", it.Code, err)
			continue
		}
		key := fmt.Sprintf("content/style-samples/%s-%s.jpg", *kind, it.Code)
		if _, err := ossClient.UploadBytes(ctx, key, data, nil); err != nil {
			log.Printf("%s: upload: %v", it.Code, err)
			continue
		}
		var meta map[string]any
		if *kind == "layout" {
			scenes := it.Scenes
			if scenes <= 0 {
				scenes = 1
			}
			meta = map[string]any{"code": it.Code, "family": it.Family, "name_en": it.NameEN, "prompt": it.Prompt, "scenes": scenes, "oss_key": key}
		} else {
			meta = map[string]any{
				"code": it.Code, "group": strings.Split(it.Code, "-")[0],
				"name_en": it.NameEN, "traits": it.Traits, "need_ref": false,
				"oss_key": key,
			}
		}
		style, _ := json.Marshal(meta)
		publicURL := strings.TrimRight(cfg.Aliyun.OSSPublicBaseURL, "/") + "/" + key
		_, err = pool.Exec(ctx, `
			INSERT INTO content_style_templates (tenant_id, level, industry, type, name, reference_url, extracted_style)
			VALUES (0, 'global', '', $4, $1, $2, $3)
			ON CONFLICT DO NOTHING`, it.Name, publicURL, style, *kind)
		if err != nil {
			log.Printf("%s: insert: %v", it.Code, err)
			continue
		}
		log.Printf("%s %s -> %s", it.Code, it.Name, publicURL)
	}
}

func loadImage(v string) ([]byte, error) {
	if strings.HasPrefix(v, "data:") {
		i := strings.Index(v, ",")
		if i < 0 {
			return nil, fmt.Errorf("bad data url")
		}
		return base64.StdEncoding.DecodeString(v[i+1:])
	}
	return os.ReadFile(v)
}
