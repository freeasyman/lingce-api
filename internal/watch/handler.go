// Package watch 是录音手表（device_type='watch'）的专用接口：登记/认证、心跳、检测、
// 自测上传、指令、固件、日志、录音列表。
//
// 依据 docs/DEVICE-STATE-CONTRACT.md（录音设备状态契约 v2）：
//   - 设备身份/生命周期/绑定都在 badge_devices；分配/回收/解绑/报废走工牌模块的同一个状态入口；
//   - 设备凭证只有：设备 secret（自己的）+ 设备 token（认证后）+ 绑定后下发的上传 token；
//   - 检测只有一个结算点（check.go）；固件区分 test/release，OTA 只下发 release（firmware.go）。
package watch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	authpkg "github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// watchManufacturerCode 是我方手表在工牌厂家表里的编码（迁移里已插入）。
	watchManufacturerCode = "lingce"
	// watchTokenTTL 设备 token 有效期：30 天；到期设备重新 auth。
	watchTokenTTL = 30 * 24 * time.Hour
	// minSecretLen 设备 secret 最短长度（设备端生成 32 字节随机数）。
	minSecretLen = 16
)

// Handler 是手表设备接口处理器。
type Handler struct {
	pool      *pgxpool.Pool
	jwtSecret string
	unbind    func(ctx context.Context, deviceID, operatorID int64) error
	github    *GitHubConfig
	sync      syncState
}

// NewHandler 创建手表设备接口处理器。
func NewHandler(pool *pgxpool.Pool) *Handler {
	return &Handler{pool: pool}
}

// SetUnbindFunc 注入"解绑"状态转换（走工牌台账的同一个服务端状态入口）。
func (h *Handler) SetUnbindFunc(fn func(ctx context.Context, deviceID, operatorID int64) error) {
	h.unbind = fn
}

// RegisterRoutes 注册手表设备路由。生命周期动作（导入除外）沿用工牌模块的
// /api/v2/badge-devices/** 接口；后台/固件只依赖这些路径与返回结构。
func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	h.jwtSecret = jwtSecret
	router.Register(mux, []router.Route{
		// 手表设备导入（手工兜底）：只写 device_type='watch' 的行。
		{Method: "POST", Path: "/api/v2/watch-devices/actions/import", Handler: h.Import,
			Auth: true, AllowedUserTypes: []string{"admin"}},
		// 设备认证：device_code + secret → device_token（公开接口，靠 secret 鉴权）。
		{Method: "POST", Path: "/api/v1/watch/auth", Handler: h.Auth},
		// 首次联网登记（认领设备 secret，幂等）。
		{Method: "POST", Path: "/api/v1/watch/register", Handler: h.Register},
		// 检测自测上传：Bearer device_token。
		{Method: "POST", Path: "/api/v1/watch/test-audio", Handler: h.UploadSelfTestAudio},
		// 心跳：Bearer device_token。
		{Method: "POST", Path: "/api/v1/watch/heartbeat", Handler: h.Heartbeat},
		// 后台下发指令 / 查看指令。
		{Method: "POST", Path: "/api/v2/watch-devices/{id}/actions/command", Handler: h.CreateCommand,
			Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-devices/{id}/commands", Handler: h.ListCommands,
			Auth: true, AllowedUserTypes: []string{"admin"}},
		// 设备指令回执（Bearer device_token）。
		{Method: "POST", Path: "/api/v1/watch/commands/{id}/ack", Handler: h.AckCommand},
		// 设备日志（pull_logs）与后台查看。
		{Method: "POST", Path: "/api/v1/watch/logs", Handler: h.UploadLogs},
		{Method: "GET", Path: "/api/v2/watch-devices/{id}/logs", Handler: h.ListLogs, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-devices/{id}/recordings", Handler: h.ListRecordings, Auth: true, AllowedUserTypes: []string{"admin"}},
		// 检测（验收）：在线 + 电量 + 固件已登记 + 这次自测录音上传。
		{Method: "POST", Path: "/api/v2/watch-devices/{id}/actions/check", Handler: h.CheckDevice, Auth: true, AllowedUserTypes: []string{"admin"}},
		// 固件：后台（列表/上传/发布/暂停/整包下载）与设备下载（公开）。
		{Method: "POST", Path: "/api/v2/watch-firmware", Handler: h.UploadFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-firmware", Handler: h.ListFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		// 固件来源：从仓库的 GitHub Release 同步（保留所有版本；新的先落草稿，人工发布）。
		{Method: "POST", Path: "/api/v2/watch-firmware/actions/sync", Handler: h.SyncFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-firmware/actions/sync/status", Handler: h.SyncFirmwareStatus, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v2/watch-firmware/{id}/actions/publish", Handler: h.PublishFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v2/watch-firmware/{id}/actions/pause", Handler: h.PauseFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-firmware/{id}/factory", Handler: h.DownloadFactory, Auth: true, AllowedUserTypes: []string{"admin"}},
		// 恢复出厂/重配：清掉设备凭证（只在发货前刷正式版、清配置时调用）。
		{Method: "POST", Path: "/api/v2/watch-devices/actions/reset-credential", Handler: h.ResetDeviceCredential, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v1/watch/firmware/{id}/download", Handler: h.DownloadFirmware},
	}, router.RouteDeps{JWTSecret: jwtSecret})
}

// isAdmin 判断当前请求是不是管理员。
func isAdmin(r *http.Request) bool {
	claims := middleware.GetUserClaims(r.Context())
	return claims != nil && claims.UserType == authpkg.UserTypeAdmin
}

// adminUserID 取当前管理员用户 id（没有返回 0）。
func adminUserID(r *http.Request) int64 {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		return 0
	}
	return claims.UserID
}

// pathID 解析路径里的正整数 id。
func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return id, nil
}

// bindingJSON 组装绑定关系（bound = 机构和员工都非空且状态在用）。
func bindingJSON(tenantID, employeeID *int64, tenantName, employeeName *string) map[string]any {
	return map[string]any{
		"bound":         tenantID != nil && employeeID != nil,
		"tenant_id":     tenantID,
		"tenant_name":   tenantName,
		"employee_id":   employeeID,
		"employee_name": employeeName,
	}
}

// hashSecret 把 secret/token 做成 sha256 十六进制（库里只存哈希）。
func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// randomHex 生成 n 字节随机数的十六进制串。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// bearerToken 取 Authorization: Bearer <token> 里的 token。
func bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// deviceIDByToken 用设备 token 找设备 id（未过期、未撤销、watch、未删）。
func (h *Handler) deviceIDByToken(r *http.Request, token string) (int64, error) {
	var id int64
	err := h.pool.QueryRow(r.Context(), `
		SELECT d.id FROM watch_device_tokens t
		JOIN badge_devices d ON d.id = t.device_id
		WHERE t.token_hash = $1 AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > NOW())
		  AND d.device_type = 'watch' AND d.deleted_at IS NULL
		LIMIT 1
	`, hashSecret(token)).Scan(&id)
	return id, err
}

// rawOrNull 空 jsonb 输出 null，避免前端显示空字符串。
func rawOrNull(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}
