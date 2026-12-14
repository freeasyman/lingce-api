package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// ImageAssetMeta 出图资产登记的上下文（哪篇内容、哪个图位、什么风格）。
type ImageAssetMeta struct {
	ContentID  int64  `json:"content_id"`
	Form       string `json:"form"`
	Kind       string `json:"kind"`
	Prompt     string `json:"prompt"`
	StyleCode  string `json:"style_code"`
	ColorCode  string `json:"color_code"`
	LayoutCode string `json:"layout_code"`
	ImageSize  string `json:"image_size"`
	BatchID    string `json:"batch_id"`
	SlotStart  int    `json:"slot_start"`
}

const imageAssetRetentionMonths = 12

// recordImageAssets 登记一批生成结果。永远只插入，不覆盖历史。
func (s *Service) recordImageAssets(ctx context.Context, tenantID int64, meta *ImageAssetMeta, urls []string) {
	if meta == nil || len(urls) == 0 {
		return
	}
	expires := time.Now().AddDate(0, imageAssetRetentionMonths, 0)
	kind := strings.TrimSpace(meta.Kind)
	if kind == "" {
		kind = "image"
	}
	for i, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		_, err := s.store.pool.Exec(ctx, `
			INSERT INTO content_image_assets
				(tenant_id, content_id, form, kind, url, prompt, style_code, color_code, layout_code,
				 image_size, batch_id, slot_index, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (tenant_id, url) DO NOTHING`,
			tenantID, nullIfZero(meta.ContentID), strings.TrimSpace(meta.Form), kind, u,
			strings.TrimSpace(meta.Prompt), strings.TrimSpace(meta.StyleCode), strings.TrimSpace(meta.ColorCode),
			strings.TrimSpace(meta.LayoutCode), strings.TrimSpace(meta.ImageSize), strings.TrimSpace(meta.BatchID),
			meta.SlotStart+i, expires)
		if err != nil {
			// 台账失败不影响出图交付
			continue
		}
	}
}

func nullIfZero(v int64) any {
	if v <= 0 {
		return nil
	}
	return v
}

// ImageAssetView 前端展示用：附带"是否当前在用"。
type ImageAssetView struct {
	ID           int64   `json:"id"`
	ContentID    int64   `json:"content_id"`
	ContentTitle string  `json:"content_title,omitempty"`
	Form         string  `json:"form"`
	Kind         string  `json:"kind"`
	URL          string  `json:"url"`
	Prompt       string  `json:"prompt"`
	StyleCode    string  `json:"style_code"`
	ColorCode    string  `json:"color_code"`
	LayoutCode   string  `json:"layout_code"`
	ImageSize    string  `json:"image_size"`
	BatchID      string  `json:"batch_id"`
	SlotIndex    int     `json:"slot_index"`
	CostQty      float64 `json:"cost_qty"`
	CreatedAt    string  `json:"created_at"`
	ExpiresAt    string  `json:"expires_at,omitempty"`
	InUse        bool    `json:"in_use"`
	Deleted      bool    `json:"deleted"`
}

// registerExistingImages 台账上线前生成的图没有记录：把内容当前在用的图补登记，
// 这样"把历史图设为当前"时，被替下去的那张仍然留在历史里（客户花过钱的图不能凭空消失）。
func (s *Service) registerExistingImages(ctx context.Context, tenantID, contentID int64) {
	var imgs, body, form string
	if err := s.store.pool.QueryRow(ctx, `
		SELECT coalesce(images,'[]'::jsonb)::text, coalesce(body,''), coalesce(form,'')
		FROM content_items WHERE tenant_id=$1 AND id=$2`, tenantID, contentID).Scan(&imgs, &body, &form); err != nil {
		return
	}
	expires := time.Now().AddDate(0, imageAssetRetentionMonths, 0)
	kind := imageKindForForm(form)
	insert := func(u, k string, slot int) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		_, _ = s.store.pool.Exec(ctx, `
			INSERT INTO content_image_assets
				(tenant_id, content_id, form, kind, url, batch_id, slot_index, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, url) DO NOTHING`,
			tenantID, contentID, form, k, u, "backfill", slot, expires)
	}
	var arr []string
	if json.Unmarshal([]byte(imgs), &arr) == nil {
		for i, u := range arr {
			insert(u, kind, i)
		}
	}
	var b map[string]any
	if json.Unmarshal([]byte(body), &b) == nil {
		if cov, ok := b["cover"].(map[string]any); ok {
			if u, ok := cov["image_url"].(string); ok {
				insert(u, "cover", 0)
			}
		}
		if items, ok := b["inline_items"].([]any); ok {
			for i, it := range items {
				if m, ok := it.(map[string]any); ok {
					if u, ok := m["url"].(string); ok {
						insert(u, "inline", i)
					}
				}
			}
		}
	}
}

// ListContentImageAssets 某篇内容的全部历史图（含当前在用标记）。
func (s *Service) ListContentImageAssets(ctx context.Context, tenantID, contentID int64) ([]ImageAssetView, error) {
	// 台账上线前的图先补登记，避免"当前在用的那张"在列表里根本不存在
	s.registerExistingImages(ctx, tenantID, contentID)
	rows, err := s.store.pool.Query(ctx, `
		SELECT id, coalesce(content_id,0), form, kind, url, coalesce(prompt,''), coalesce(style_code,''),
		       coalesce(color_code,''), coalesce(layout_code,''), coalesce(image_size,''), coalesce(batch_id,''),
		       slot_index, cost_qty, created_at::text, coalesce(expires_at::text,''), deleted_at IS NOT NULL
		FROM content_image_assets
		WHERE tenant_id=$1 AND content_id=$2
		ORDER BY created_at DESC, id DESC`, tenantID, contentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inUse, _ := s.currentImageURLSet(ctx, tenantID, contentID)
	out := make([]ImageAssetView, 0, 32)
	for rows.Next() {
		var v ImageAssetView
		if err := rows.Scan(&v.ID, &v.ContentID, &v.Form, &v.Kind, &v.URL, &v.Prompt, &v.StyleCode,
			&v.ColorCode, &v.LayoutCode, &v.ImageSize, &v.BatchID, &v.SlotIndex, &v.CostQty,
			&v.CreatedAt, &v.ExpiresAt, &v.Deleted); err != nil {
			return nil, err
		}
		v.InUse = inUse[v.URL]
		out = append(out, v)
	}
	return out, rows.Err()
}

// currentImageURLSet 当前内容正在使用的图片 URL 集合（images + cover + inline_items）。
func (s *Service) currentImageURLSet(ctx context.Context, tenantID, contentID int64) (map[string]bool, error) {
	var imgs, body string
	err := s.store.pool.QueryRow(ctx, `
		SELECT coalesce(images,'[]'::jsonb)::text, coalesce(body,'') FROM content_items
		WHERE tenant_id=$1 AND id=$2`, tenantID, contentID).Scan(&imgs, &body)
	if err != nil {
		return map[string]bool{}, nil
	}
	set := map[string]bool{}
	var arr []string
	if json.Unmarshal([]byte(imgs), &arr) == nil {
		for _, u := range arr {
			if u != "" {
				set[u] = true
			}
		}
	}
	var b map[string]any
	if json.Unmarshal([]byte(body), &b) == nil {
		if cov, ok := b["cover"].(map[string]any); ok {
			if u, ok := cov["image_url"].(string); ok && u != "" {
				set[u] = true
			}
		}
		if items, ok := b["inline_items"].([]any); ok {
			for _, it := range items {
				if m, ok := it.(map[string]any); ok {
					if u, ok := m["url"].(string); ok && u != "" {
						set[u] = true
					}
				}
			}
		}
	}
	return set, nil
}

// RestoreImageAsset 把一张历史图设回当前内容。
// 同 kind+slot 能放就放；放不下就追加到末尾。
func (s *Service) RestoreImageAsset(ctx context.Context, tenantID, contentID, assetID int64) (map[string]any, error) {
	var url, kind string
	var slot int
	err := s.store.pool.QueryRow(ctx, `
		SELECT url, kind, slot_index FROM content_image_assets
		WHERE tenant_id=$1 AND content_id=$2 AND id=$3 AND deleted_at IS NULL`,
		tenantID, contentID, assetID).Scan(&url, &kind, &slot)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, NewBizError("asset_not_found", "这张历史图不存在")
		}
		return nil, err
	}

	// 先把当前在用的图补进台账，否则被替换掉的那张会从历史里消失
	s.registerExistingImages(ctx, tenantID, contentID)

	var imagesRaw, bodyRaw string
	if err := s.store.pool.QueryRow(ctx, `
		SELECT coalesce(images,'[]'::jsonb)::text, coalesce(body,'') FROM content_items
		WHERE tenant_id=$1 AND id=$2`, tenantID, contentID).Scan(&imagesRaw, &bodyRaw); err != nil {
		return nil, err
	}
	var images []string
	_ = json.Unmarshal([]byte(imagesRaw), &images)
	var body map[string]any
	if bodyRaw != "" {
		_ = json.Unmarshal([]byte(bodyRaw), &body)
	}
	if body == nil {
		body = map[string]any{}
	}

	placed := "current"
	switch kind {
	case "cover":
		if cov, ok := body["cover"].(map[string]any); ok {
			cov["image_url"] = url
		} else {
			body["cover"] = map[string]any{"image_url": url}
		}
	case "inline":
		items, _ := body["inline_items"].([]any)
		idx := slot
		if idx < 0 || idx >= len(items) {
			idx = len(items)
			items = append(items, map[string]any{"anchor_index": 0, "url": url})
			placed = fmt.Sprintf("append:%d", idx)
		} else {
			if m, ok := items[idx].(map[string]any); ok {
				m["url"] = url
			}
		}
		body["inline_items"] = items
	default: // card / image / shot / poster 都落在 images 槽位
		for len(images) < slot+1 {
			images = append(images, "")
		}
		if slot < 0 || slot >= len(images) {
			images = append(images, url)
			placed = fmt.Sprintf("append:%d", len(images)-1)
		} else {
			images[slot] = url
		}
		if kind == "poster" {
			// 海报只有一张：主图同步
			body["poster_image"] = url
		}
	}
	imagesJSON, _ := json.Marshal(images)
	bodyJSON, _ := json.Marshal(body)
	if _, err := s.store.pool.Exec(ctx, `
		UPDATE content_items SET images=$3::jsonb, body=$4 WHERE tenant_id=$1 AND id=$2`,
		tenantID, contentID, string(imagesJSON), string(bodyJSON)); err != nil {
		return nil, err
	}
	return map[string]any{"url": url, "placed": placed}, nil
}

// DeleteImageAsset 软删除（客户主动删除才走这里；到期只隐藏不删）。
func (s *Service) DeleteImageAsset(ctx context.Context, tenantID, contentID, assetID int64) error {
	_, err := s.store.pool.Exec(ctx, `
		UPDATE content_image_assets SET deleted_at=now()
		WHERE tenant_id=$1 AND content_id=$2 AND id=$3`, tenantID, contentID, assetID)
	return err
}

// ListTenantImageAssets 机构级图片库（跨内容检索）。
func (s *Service) ListTenantImageAssets(ctx context.Context, tenantID int64, form, keyword string, limit, offset int) (map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	args := []any{tenantID}
	where := "a.tenant_id=$1 AND a.deleted_at IS NULL"
	if f := strings.TrimSpace(form); f != "" {
		args = append(args, f)
		where += fmt.Sprintf(" AND a.form=$%d", len(args))
	}
	if k := strings.TrimSpace(keyword); k != "" {
		args = append(args, "%"+k+"%")
		where += fmt.Sprintf(" AND (a.url ILIKE $%d OR a.prompt ILIKE $%d OR c.title ILIKE $%d)", len(args), len(args), len(args))
	}
	var total int
	if err := s.store.pool.QueryRow(ctx, `
		SELECT count(*) FROM content_image_assets a LEFT JOIN content_items c ON c.id=a.content_id
		WHERE `+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	args = append(args, limit, offset)
	rows, err := s.store.pool.Query(ctx, fmt.Sprintf(`
		SELECT a.id, coalesce(a.content_id,0), coalesce(c.title,''), a.form, a.kind, a.url, coalesce(a.prompt,''),
		       coalesce(a.style_code,''), coalesce(a.color_code,''), coalesce(a.layout_code,''),
		       coalesce(a.image_size,''), coalesce(a.batch_id,''), a.slot_index, a.cost_qty,
		       a.created_at::text, coalesce(a.expires_at::text,'')
		FROM content_image_assets a LEFT JOIN content_items c ON c.id=a.content_id
		WHERE %s ORDER BY a.created_at DESC, a.id DESC LIMIT $%d OFFSET $%d`, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ImageAssetView, 0, limit)
	for rows.Next() {
		var v ImageAssetView
		if err := rows.Scan(&v.ID, &v.ContentID, &v.ContentTitle, &v.Form, &v.Kind, &v.URL, &v.Prompt,
			&v.StyleCode, &v.ColorCode, &v.LayoutCode, &v.ImageSize, &v.BatchID, &v.SlotIndex,
			&v.CostQty, &v.CreatedAt, &v.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	var costTotal float64
	for _, v := range out {
		costTotal += v.CostQty
	}
	return map[string]any{"items": out, "total": total, "cost_on_page": costTotal}, nil
}

// ensure httputil import is used (租户隔离错误文案统一走它)
var _ = httputil.WriteSuccess

// formOfContent 容错取内容形式（rec.Form 是原始字段）。
func formOfContent(form string) string { return strings.TrimSpace(form) }

// imageKindForForm 图位类型：海报=poster、分镜=shot、文章=inline、朋友圈=image、图文=card。
func imageKindForForm(form string) string {
	switch strings.TrimSpace(form) {
	case "poster":
		return "poster"
	case "storyboard":
		return "shot"
	case "article":
		return "inline"
	case "moments":
		return "image"
	default:
		return "card"
	}
}

// batchIDFor 一次出图任务的批次号（内容+阶段+秒级时间），用于把同批图归到一起。
func batchIDFor(contentID int64, stage string) string {
	return fmt.Sprintf("%d-%s-%d", contentID, stage, time.Now().Unix())
}
