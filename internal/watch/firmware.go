// firmware.go 固件表：上传/列表/发布/暂停/整包下载/设备下载/OTA 清单（只下发正式版）。

package watch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// WatchFirmware 是手表固件发布记录（列表用，不含二进制）。
type WatchFirmware struct {
	ID          int64      `json:"id"`
	Version     string     `json:"version"`
	Model       string     `json:"model"`
	Channel     string     `json:"channel"`
	Variant     string     `json:"variant"`
	Size        int        `json:"size"`
	SHA256      string     `json:"sha256"`
	HasFactory  bool       `json:"has_factory"`
	FactorySize int        `json:"factory_size"`
	Signature   string     `json:"signature"`
	Filename    string     `json:"filename"`
	Notes       string     `json:"notes"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
}

// UploadFirmware 后台上传固件（multipart：file + version + notes + signature）。
// 服务端自己算 sha256；签名由发布方离线用私钥签好。
func (h *Handler) UploadFirmware(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can upload firmware")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		httputil.WriteBadRequest(w, "invalid multipart form")
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		httputil.WriteBadRequest(w, "缺少固件文件（file 字段）")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64<<20))
	if err != nil || len(data) == 0 {
		httputil.WriteBadRequest(w, "读取固件失败")
		return
	}
	version := strings.TrimSpace(r.FormValue("version"))
	if version == "" {
		httputil.WriteBadRequest(w, "version is required")
		return
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	sig := strings.TrimSpace(r.FormValue("signature"))
	notes := r.FormValue("notes")
	variant := strings.ToLower(strings.TrimSpace(r.FormValue("variant")))
	if variant == "" {
		variant = "release"
	}
	if variant != "test" && variant != "release" {
		httputil.WriteBadRequest(w, "variant 只能是 test 或 release")
		return
	}
	// 出厂整包（可选）：USB 整机烧录用；没有就只存 OTA 用的 app 镜像。
	var factoryData []byte
	factoryName := ""
	factorySHA := ""
	if ff, ffh, ferr := r.FormFile("factory_file"); ferr == nil {
		defer ff.Close()
		factoryData, err = io.ReadAll(io.LimitReader(ff, 64<<20))
		if err != nil {
			httputil.WriteBadRequest(w, "读取出厂整包失败")
			return
		}
		factoryName = ffh.Filename
		if len(factoryData) > 0 {
			fsum := sha256.Sum256(factoryData)
			factorySHA = hex.EncodeToString(fsum[:])
		}
	}
	var id int64
	err = h.pool.QueryRow(r.Context(), `
		INSERT INTO watch_firmware (version, size, sha256, signature, filename, notes, status, data, created_by,
		                            variant, factory_data, factory_sha256, factory_size)
		VALUES ($1, $2, $3, $4, $5, $6, 'draft', $7, $8, $9, $10, $11, $12)
		RETURNING id
	`, version, len(data), sha, sig, fh.Filename, notes, data, claims.UserID,
		variant, factoryData, factorySHA, len(factoryData)).Scan(&id)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "version": version, "sha256": sha, "size": len(data),
		"variant": variant, "status": "draft", "has_factory": len(factoryData) > 0, "factory_file": factoryName})
}

// ListFirmware 固件列表（后台）。
func (h *Handler) ListFirmware(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can list firmware")
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, version, model, channel, variant, size, sha256, signature, filename, notes, status,
		       factory_size, created_at, published_at
		FROM watch_firmware ORDER BY id DESC LIMIT 50
	`)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := make([]WatchFirmware, 0, 8)
	for rows.Next() {
		var it WatchFirmware
		if err := rows.Scan(&it.ID, &it.Version, &it.Model, &it.Channel, &it.Variant, &it.Size, &it.SHA256, &it.Signature,
			&it.Filename, &it.Notes, &it.Status, &it.FactorySize, &it.CreatedAt, &it.PublishedAt); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		it.HasFactory = it.FactorySize > 0
		items = append(items, it)
	}
	httputil.WriteSuccess(w, items)
}

// PublishFirmware 发布固件（status=published）；其它已发布的同版本会被 pause。
func (h *Handler) PublishFirmware(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can publish firmware")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "invalid firmware id")
		return
	}
	var version string
	if err := h.pool.QueryRow(r.Context(), `SELECT version FROM watch_firmware WHERE id = $1`, id).Scan(&version); err != nil {
		httputil.WriteNotFound(w, "firmware not found")
		return
	}
	_, _ = h.pool.Exec(r.Context(), `UPDATE watch_firmware SET status = 'paused' WHERE status = 'published' AND id <> $1`, id)
	if _, err := h.pool.Exec(r.Context(), `UPDATE watch_firmware SET status = 'published', published_at = NOW() WHERE id = $1`, id); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "version": version, "status": "published"})
}

// PauseFirmware 暂停发布（设备下次心跳不再收到该版本）。
func (h *Handler) PauseFirmware(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can pause firmware")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "invalid firmware id")
		return
	}
	if _, err := h.pool.Exec(r.Context(), `UPDATE watch_firmware SET status = 'paused' WHERE id = $1`, id); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "status": "paused"})
}

// DownloadFirmware 设备下载固件（公开；固件带签名，完整性靠设备端校验）。
func (h *Handler) DownloadFirmware(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "invalid firmware id")
		return
	}
	var data []byte
	var filename string
	err = h.pool.QueryRow(r.Context(), `SELECT data, filename FROM watch_firmware WHERE id = $1`, id).Scan(&data, &filename)
	if err != nil {
		httputil.WriteNotFound(w, "firmware not found")
		return
	}
	if filename == "" {
		filename = fmt.Sprintf("firmware-%d.bin", id)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	_, _ = w.Write(data)
}

// DownloadFactory 后台下载出厂整包（USB 整机烧录用；仅管理员）。
func (h *Handler) DownloadFactory(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can download factory image")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "invalid firmware id")
		return
	}
	var data []byte
	var version string
	err = h.pool.QueryRow(r.Context(), `SELECT factory_data, version FROM watch_firmware WHERE id = $1 AND factory_size > 0`, id).Scan(&data, &version)
	if err != nil || len(data) == 0 {
		httputil.WriteNotFound(w, "factory image not found")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\"lingce-watch-factory-"+version+".bin\"")
	_, _ = w.Write(data)
}

// firmwareManifest 返回给设备的最新固件信息（没有新版本返回 nil）。
// 只下发正式版（variant=release）；测试版只用于 USB 产线烧录。
// 设备上报的 firmware_version 与已发布版本的 version 相同则视为已升级。
func (h *Handler) firmwareManifest(r *http.Request, deviceFirmwareVersion string) map[string]any {
	var id int64
	var version, sha, sig string
	var size int
	err := h.pool.QueryRow(r.Context(), `
		SELECT id, version, sha256, signature, size FROM watch_firmware
		WHERE status = 'published' AND variant = 'release' ORDER BY id DESC LIMIT 1
	`).Scan(&id, &version, &sha, &sig, &size)
	if err != nil || version == "" || size == 0 {
		return nil
	}
	if strings.TrimSpace(deviceFirmwareVersion) == version {
		return nil
	}
	url := fmt.Sprintf("%s/api/v1/watch/firmware/%d/download", strings.TrimRight(h.apiBase(r), "/"), id)
	return map[string]any{
		"version": version, "url": url, "sha256": sha, "signature": sig, "size": size,
	}
}

// apiBase 用请求的 Host 拼出 API 根地址（dev: http://192.168.18.22:18080）。
func (h *Handler) apiBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

var _ = json.Marshal
