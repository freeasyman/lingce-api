// Command fix-style-samples 把样式样张从私有桶 lingce-test 复制到公网桶 lince，
// 并把 dev / prod 两边的 reference_url 改成公网地址（否则前端样张裂图）。
//
// 用法：go run ./cmd/fix-style-samples -config ./configs/dev.toml -prod-dsn "postgres://..."
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	cfgPath := flag.String("config", "./configs/dev.toml", "config path（取 OSS 凭据）")
	prodDSN := flag.String("prod-dsn", os.Getenv("PROD_DSN"), "prod dsn（可选，给了就一起更新）")
	dry := flag.Bool("dry", false, "只打印")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx := context.Background()

	src, err := oss.NewClient(cfg.Aliyun.OSSEndpoint, cfg.Aliyun.AccessKeyID, cfg.Aliyun.AccessKeySecret, "lingce-test", "https://lingce-test.oss-cn-beijing.aliyuncs.com")
	if err != nil {
		log.Fatalf("oss src: %v", err)
	}
	dst, err := oss.NewClient(cfg.Aliyun.OSSEndpoint, cfg.Aliyun.AccessKeyID, cfg.Aliyun.AccessKeySecret, "lince", "https://lince.oss-cn-beijing.aliyuncs.com")
	if err != nil {
		log.Fatalf("oss dst: %v", err)
	}

	devPool, err := pgxpool.New(ctx, cfg.Database.DSN())
	if err != nil {
		log.Fatalf("dev db: %v", err)
	}
	defer devPool.Close()
	var prodPool *pgxpool.Pool
	if *prodDSN != "" {
		prodPool, err = pgxpool.New(ctx, *prodDSN)
		if err != nil {
			log.Fatalf("prod db: %v", err)
		}
		defer prodPool.Close()
	}

	rows, err := devPool.Query(ctx, `
		SELECT type, COALESCE(extracted_style->>'code',''), reference_url
		FROM content_style_templates
		WHERE tenant_id=0 AND reference_url LIKE '%lingce-test%'
		ORDER BY type, id`)
	if err != nil {
		log.Fatalf("query: %v", err)
	}
	type row struct{ typ, code, url string }
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.typ, &r.code, &r.url); err != nil {
			log.Fatalf("scan: %v", err)
		}
		list = append(list, r)
	}
	rows.Close()
	log.Printf("待迁移样张 %d 条", len(list))

	ok, fail := 0, 0
	for _, r := range list {
		u, err := url.Parse(r.url)
		if err != nil {
			log.Printf("%s 解析失败: %v", r.code, err)
			fail++
			continue
		}
		srcKey := strings.TrimPrefix(u.Path, "/")
		targetKey := fmt.Sprintf("content/style-samples/%s-%s.jpg", r.typ, r.code)

		signed, err := src.GetSignedURL(srcKey, 900)
		if err != nil {
			log.Printf("%s 签名失败: %v", r.code, err)
			fail++
			continue
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, signed, nil)
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			log.Printf("%s 下载失败: %v", r.code, err)
			fail++
			continue
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(data) == 0 {
			log.Printf("%s 下载异常: %d %d bytes", r.code, resp.StatusCode, len(data))
			fail++
			continue
		}
		if *dry {
			log.Printf("%s -> %s (%d bytes)", r.code, targetKey, len(data))
			ok++
			continue
		}
		if _, err := dst.UploadBytes(ctx, targetKey, data, nil); err != nil {
			log.Printf("%s 上传失败: %v", r.code, err)
			fail++
			continue
		}
		publicURL := "https://lince.oss-cn-beijing.aliyuncs.com/" + targetKey
		if _, err := devPool.Exec(ctx, `UPDATE content_style_templates SET reference_url=$1 WHERE tenant_id=0 AND type=$2 AND extracted_style->>'code'=$3`, publicURL, r.typ, r.code); err != nil {
			log.Printf("%s dev 更新失败: %v", r.code, err)
		}
		if prodPool != nil {
			if _, err := prodPool.Exec(ctx, `UPDATE content_style_templates SET reference_url=$1 WHERE tenant_id=0 AND type=$2 AND extracted_style->>'code'=$3`, publicURL, r.typ, r.code); err != nil {
				log.Printf("%s prod 更新失败: %v", r.code, err)
			}
		}
		ok++
		log.Printf("%s -> %s", r.code, publicURL)
	}
	log.Printf("完成：成功 %d，失败 %d", ok, fail)
}
