package content

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	ossutil "github.com/freeasyman/lingce-api/pkg/oss"
)

const contentAssetMaxBytes = 10 * 1024 * 1024

var contentAssetExts = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
}

// UploadContentAsset 上传内容图片素材（品牌素材：logo/二维码/医生照片等）→ OSS，返回 URL。
func (h *Handler) UploadContentAsset(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	if h.service.ossClient == nil {
		httputil.WriteInternalError(w, "对象存储未配置，暂时无法上传")
		return
	}
	if err := r.ParseMultipartForm(contentAssetMaxBytes); err != nil {
		httputil.WriteBadRequest(w, "上传内容过大或格式错误")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httputil.WriteBadRequest(w, "缺少 file 字段")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	contentType, ok := contentAssetExts[ext]
	if !ok {
		httputil.WriteBadRequest(w, "只支持 jpg/png/webp/gif/svg")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(file, contentAssetMaxBytes+1))
	if err != nil {
		writeContentError(w, err)
		return
	}
	if int64(len(payload)) > contentAssetMaxBytes {
		httputil.WriteBadRequest(w, "图片超过 10MB")
		return
	}

	key := ossutil.GenerateObjectKey("content/assets/"+itoa(tenantID), ext)
	url, err := h.service.ossClient.UploadBytes(r.Context(), key, payload, &ossutil.UploadOptions{ContentType: contentType})
	if err != nil {
		httputil.WriteInternalError(w, "上传失败: "+err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"url": url})
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ProxyContentImage 图片代理：dev 桶私有，浏览器直链 403；这里签名后 302 跳转。
// 只允许 content/ 前缀的自家对象，杜绝代理任意 URL。
// signOSSURL 把 OSS 私有 bucket 的直链换成本服务签名的临时链接（导出打包用）。
// signOSSURLWithExpiry 与 signOSSURL 相同，但指定有效期（秒）。
// 用于"复制到公众号"：微信编辑器要抓外链图，必须给足有效期（默认 2 小时）。
func (s *Service) signOSSURLWithExpiry(raw string, expires int64) string {
	if s.ossClient == nil || strings.TrimSpace(raw) == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !strings.Contains(u.Host, "aliyuncs.com") {
		return raw
	}
	key := strings.TrimPrefix(u.Path, "/")
	if !strings.HasPrefix(key, "content/") {
		return raw
	}
	if expires <= 0 {
		expires = 7200
	}
	if signed, err := s.ossClient.GetSignedURL(key, expires); err == nil && signed != "" {
		return signed
	}
	return raw
}

func (s *Service) signOSSURL(raw string) string {
	if s.ossClient == nil || strings.TrimSpace(raw) == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !strings.Contains(u.Host, "aliyuncs.com") {
		return raw
	}
	key := strings.TrimPrefix(u.Path, "/")
	if !strings.HasPrefix(key, "content/") {
		return raw
	}
	if signed, err := s.ossClient.GetSignedURL(key, 600); err == nil && signed != "" {
		return signed
	}
	return raw
}

func (h *Handler) ProxyContentImage(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	// 运营管理台平台管理员没有机构租户，也需要代理查看内容库图片；
	// 员工仍沿用原来的租户校验。
	if claims.UserType != auth.UserTypeAdmin {
		if _, ok := tenantOf(r); !ok {
			httputil.WriteUnauthorized(w, "Invalid token")
			return
		}
	}
	raw := r.URL.Query().Get("url")
	if raw == "" {
		httputil.WriteBadRequest(w, "缺少 url")
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		httputil.WriteBadRequest(w, "url 格式错误")
		return
	}
	key := u.Path
	key = strings.TrimPrefix(key, "/")
	if !strings.HasPrefix(key, "content/") || strings.Contains(key, "..") {
		httputil.WriteBadRequest(w, "只允许代理 content/ 前缀的对象")
		return
	}
	if h.service.ossClient != nil {
		signed, err := h.service.ossClient.GetSignedURL(key, 300)
		if err == nil && signed != "" {
			http.Redirect(w, r, signed, http.StatusFound)
			return
		}
	}
	// 兜底：直连下载流式转发
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Get(raw)
	if err != nil || resp.StatusCode != http.StatusOK {
		httputil.WriteInternalError(w, "图片获取失败")
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	_, _ = io.Copy(w, resp.Body)
}

// SignContentURLs 把内容图片 URL 换成可公网访问的临时签名链接（复制到公众号时用）。
func (h *Handler) SignContentURLs(w http.ResponseWriter, r *http.Request) {
	if _, ok := tenantOf(r); !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		URLs    []string `json:"urls"`
		Expires int64    `json:"expires"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.URLs) == 0 {
		httputil.WriteBadRequest(w, "urls are required")
		return
	}
	out := make([]string, 0, len(req.URLs))
	for _, u := range req.URLs {
		out = append(out, h.service.signOSSURLWithExpiry(u, req.Expires))
	}
	httputil.WriteSuccess(w, map[string]any{"urls": out})
}
