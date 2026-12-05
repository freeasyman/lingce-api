package content

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// ExportImagesZip 把多张图片（公网 URL）打包成 ZIP 下载。
func (h *Handler) ExportImagesZip(w http.ResponseWriter, r *http.Request) {
	if _, ok := tenantOf(r); !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		URLs       []string `json:"urls"`
		Name       string   `json:"name"`
		CoverFirst bool     `json:"cover_first"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	if len(req.URLs) == 0 {
		httputil.WriteBadRequest(w, "urls is required")
		return
	}
	buf, ok := buildImagesZip(r.Context(), req.URLs, h.service.signOSSURL, req.CoverFirst)
	if !ok {
		httputil.WriteInternalError(w, "所有图片下载失败")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "卡片图"
	}
	encoded := url.QueryEscape(name + ".zip")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="content-images.zip"; filename*=UTF-8''%s`, encoded))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// buildImagesZip 逐张下载并打包，返回 (zip buffer, 是否至少成功一张)。
func buildImagesZip(ctx context.Context, urls []string, sign func(string) string, coverFirst ...bool) (*bytes.Buffer, bool) {
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	client := &http.Client{}
	ok := 0
	for i, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if sign != nil {
			u = sign(u)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		data, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		name := fmt.Sprintf("卡%d.png", i+1)
		if len(coverFirst) > 0 && coverFirst[0] {
			if i == 0 {
				name = "01-封面.png"
			} else {
				name = fmt.Sprintf("%02d-配图.png", i+1)
			}
		}
		f, err := zw.Create(name)
		if err != nil {
			continue
		}
		if _, err := f.Write(data); err != nil {
			continue
		}
		ok++
	}
	_ = zw.Close()
	return buf, ok > 0
}

// ExportDocx 把标题 + 卡片正文 + 发布包导出成 Word docx。
func (h *Handler) ExportDocx(w http.ResponseWriter, r *http.Request) {
	if _, ok := tenantOf(r); !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		Title             string                  `json:"title"`
		Cards             []docxCard              `json:"cards"`
		PublishPackage    map[string]any          `json:"publish_package"`
		Images            []string                `json:"images"`
		Mode              string                  `json:"mode"`
		Cover             map[string]any          `json:"cover"`
		Segments          []docxScriptSegment     `json:"segments"`
		Bgm               string                  `json:"bgm"`
		Brand             string                  `json:"brand"`
		GlobalEditing     map[string]any          `json:"global_editing"`
		Chapters          []docxStoryboardChapter `json:"chapters"`
		MaterialChecklist []docxMaterial          `json:"material_checklist"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	var data []byte
	var buildErr error
	if len(req.Chapters) > 0 {
		data, buildErr = buildStoryboardDocx(req.Title, req.GlobalEditing, req.Chapters, req.MaterialChecklist, req.PublishPackage, req.Images)
	} else if len(req.Segments) > 0 {
		data, buildErr = buildScriptDocx(req.Title, req.Mode, req.Cover, req.Segments, req.Bgm, req.Brand, req.PublishPackage)
	} else {
		data, buildErr = buildDocx(req.Title, req.Cards, req.PublishPackage, req.Images)
	}
	if buildErr != nil {
		httputil.WriteInternalError(w, "生成 docx 失败: "+buildErr.Error())
		return
	}
	encoded := url.QueryEscape(exportFileName(req.Title, req.Mode, len(req.Chapters) > 0, len(req.Segments) > 0))
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="content.docx"; filename*=UTF-8''%s`, encoded))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}


// exportFileName 导出文件名：口播三态、分镜、图文各自可区分，
// 否则三个按钮下下来全叫"内容.docx"，浏览器还会自动改名（（1）（2））。
func exportFileName(title, mode string, hasChapters, hasSegments bool) string {
	base := strings.TrimSpace(title)
	if base == "" {
		base = "内容"
	}
	switch {
	case hasChapters:
		return base + "-分镜脚本.docx"
	case hasSegments:
		tag := map[string]string{"recite": "念词稿", "full": "完整方案", "edit": "剪辑指引"}[strings.TrimSpace(mode)]
		if tag == "" {
			tag = "口播稿"
		}
		return base + "-" + tag + ".docx"
	default:
		return base + ".docx"
	}
}

// ExportDocxGet 是 ExportDocx 的 GET 版本，payload 放在 query（base64），用于导航式下载。
func (h *Handler) ExportDocxGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := tenantOf(r); !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	raw := r.URL.Query().Get("payload")
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		httputil.WriteBadRequest(w, "Invalid payload")
		return
	}
	var req struct {
		Title             string                  `json:"title"`
		Cards             []docxCard              `json:"cards"`
		PublishPackage    map[string]any          `json:"publish_package"`
		Images            []string                `json:"images"`
		Mode              string                  `json:"mode"`
		Cover             map[string]any          `json:"cover"`
		Segments          []docxScriptSegment     `json:"segments"`
		Bgm               string                  `json:"bgm"`
		Brand             string                  `json:"brand"`
		GlobalEditing     map[string]any          `json:"global_editing"`
		Chapters          []docxStoryboardChapter `json:"chapters"`
		MaterialChecklist []docxMaterial          `json:"material_checklist"`
	}
	if err := json.Unmarshal(decoded, &req); err != nil {
		httputil.WriteBadRequest(w, "Invalid payload json")
		return
	}
	var data []byte
	var buildErr error
	if len(req.Chapters) > 0 {
		data, buildErr = buildStoryboardDocx(req.Title, req.GlobalEditing, req.Chapters, req.MaterialChecklist, req.PublishPackage, req.Images)
	} else if len(req.Segments) > 0 {
		data, buildErr = buildScriptDocx(req.Title, req.Mode, req.Cover, req.Segments, req.Bgm, req.Brand, req.PublishPackage)
	} else {
		data, buildErr = buildDocx(req.Title, req.Cards, req.PublishPackage, req.Images)
	}
	if buildErr != nil {
		httputil.WriteInternalError(w, "生成 docx 失败: "+buildErr.Error())
		return
	}
	encoded := url.QueryEscape(exportFileName(req.Title, req.Mode, len(req.Chapters) > 0, len(req.Segments) > 0))
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="content.docx"; filename*=UTF-8''%s`, encoded))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ExportImagesZipGet 是 ExportImagesZip 的 GET 版本，urls 放在 query（base64 JSON），用于导航式下载。
func (h *Handler) ExportImagesZipGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := tenantOf(r); !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	raw := r.URL.Query().Get("urls")
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		httputil.WriteBadRequest(w, "Invalid urls")
		return
	}
	var urls []string
	if err := json.Unmarshal(decoded, &urls); err != nil || len(urls) == 0 {
		httputil.WriteBadRequest(w, "Invalid urls json")
		return
	}
	coverFirst := r.URL.Query().Get("cover") == "1"
	buf, ok := buildImagesZip(r.Context(), urls, h.service.signOSSURL, coverFirst)
	if !ok {
		httputil.WriteInternalError(w, "所有图片下载失败")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = "卡片图"
	}
	encoded := url.QueryEscape(name + ".zip")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="content-images.zip"; filename*=UTF-8''%s`, encoded))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
