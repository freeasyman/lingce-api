// Package watch 是手表设备（watch）的专用接口：设备凭证、心跳、导入。
//
// 手表作为 badge_devices 的一类设备（device_type='watch'）纳入现有工牌台账；
// 绑定/解绑/回收/报废/验收等生命周期动作复用工牌（badge）模块的现有接口，
// 这里只补手表特有的部分：设备 secret、设备 token、心跳。
package watch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	authpkg "github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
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
}

// SetUnbindFunc 注入"解绑"状态转换（走工牌台账的同一个服务端状态入口）。
func (h *Handler) SetUnbindFunc(fn func(ctx context.Context, deviceID, operatorID int64) error) {
	h.unbind = fn
}

// NewHandler 创建手表设备接口处理器。
func NewHandler(pool *pgxpool.Pool) *Handler {
	return &Handler{pool: pool}
}

// RegisterRoutes 注册手表设备路由。
// 生命周期动作（导入除外）沿用工牌模块的 /api/v2/badge-devices/** 接口。
func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	h.jwtSecret = jwtSecret
	router.Register(mux, []router.Route{
		// 手表设备导入（运营后台）：只写 device_type='watch' 的行。
		{Method: "POST", Path: "/api/v2/watch-devices/actions/import", Handler: h.Import,
			Auth: true, AllowedUserTypes: []string{"admin"}},
		// 设备认证：device_code + secret → device_token（公开接口，靠 secret 鉴权）。
		{Method: "POST", Path: "/api/v1/watch/auth", Handler: h.Auth},
		// 首次联网自动登记（设备 secret 首次认领）。
		{Method: "POST", Path: "/api/v1/watch/register", Handler: h.Register},
		// 检测（验收）测试录音：Bearer device_token。
		{Method: "POST", Path: "/api/v1/watch/test-audio", Handler: h.UploadTestAudio},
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
		// 手表"检测/验收"：在线 + 电量 + 固件 + 最近一次录音测试通过。
		{Method: "POST", Path: "/api/v2/watch-devices/{id}/actions/check", Handler: h.CheckDevice, Auth: true, AllowedUserTypes: []string{"admin"}},
		// OTA 固件表（后台）/ 下载（设备，公开）。
		{Method: "POST", Path: "/api/v2/watch-firmware", Handler: h.UploadFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-firmware", Handler: h.ListFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v2/watch-firmware/{id}/actions/publish", Handler: h.PublishFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v2/watch-firmware/{id}/actions/pause", Handler: h.PauseFirmware, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v2/watch-firmware/{id}/factory", Handler: h.DownloadFactory, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v2/watch-devices/actions/reset-credential", Handler: h.ResetDeviceCredential, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v1/watch/firmware/{id}/download", Handler: h.DownloadFirmware},
	}, router.RouteDeps{JWTSecret: jwtSecret})
}

type importRequest struct {
	Devices       []string `json:"devices"`
	HardwareModel string   `json:"hardware_model"`
	ImportBatchNo string   `json:"import_batch_no"`
}

// Import 把手表设备码导入工牌台账（device_type='watch'）。
// 已存在的设备码视为重复跳过；导入后状态为待验收、在库、待检测。
func (h *Handler) Import(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	operatorID := int64(0)
	if claims != nil {
		operatorID = claims.UserID
	}
	var req importRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if len(req.Devices) == 0 {
		httputil.WriteBadRequest(w, "devices is required")
		return
	}

	ctx := r.Context()
	// 厂家行（迁移里已插入；这里兜底一次）。
	var manufacturerID int64
	var appID string
	err := h.pool.QueryRow(ctx, `
		SELECT id, COALESCE(NULLIF(TRIM(app_id), ''), '')
		FROM badge_manufacturers WHERE code = $1 LIMIT 1
	`, watchManufacturerCode).Scan(&manufacturerID, &appID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = h.pool.QueryRow(ctx, `
			INSERT INTO badge_manufacturers (code, name, app_id, auth_type, status)
			VALUES ($1, '灵策', 'lingce-watch', 'none', 'enabled')
			RETURNING id, app_id
		`, watchManufacturerCode).Scan(&manufacturerID, &appID)
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if appID == "" {
		appID = "lingce-watch"
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	batchNo := strings.TrimSpace(req.ImportBatchNo)
	if batchNo == "" {
		batchNo = "watch-" + time.Now().Format("20060102150405")
	}
	imported, duplicated, failed := 0, 0, 0
	for _, raw := range req.Devices {
		code := strings.TrimSpace(raw)
		if code == "" {
			failed++
			continue
		}
		// 查同编号设备（含已删除的）：未删除 → 重复；已删除 → 复活成待验收（重新入库）。
		var exists int64
		var isDeleted bool
		err := tx.QueryRow(ctx, `
			SELECT id, deleted_at IS NOT NULL FROM badge_devices
			WHERE device_no = $1
			ORDER BY (deleted_at IS NULL) DESC, id DESC
			LIMIT 1
		`, code).Scan(&exists, &isDeleted)
		if err == nil && isDeleted {
			// 之前从台账删掉的同一台设备：清掉删除标记，重置为「待验收 / 仓库 / 待检测 / 未分配」
			if _, uerr := tx.Exec(ctx, `
				UPDATE badge_devices
				SET deleted_at = NULL, manufacturer_id = $2, app_id = $3, manufacturer_code = $4,
				    manufacturer_name = '灵策', hardware_model = NULLIF($5, ''), device_type = 'watch',
				    status = 'pending_acceptance', health_status = 'unknown', position = 'warehouse',
				    availability = 'pending_check', tenant_id = NULL, tenant_name = NULL,
				    employee_id = NULL, employee_name = NULL, import_batch_no = $6, updated_at = NOW()
				WHERE id = $1
			`, exists, manufacturerID, appID, watchManufacturerCode, strings.TrimSpace(req.HardwareModel), batchNo); uerr != nil {
				failed++
				slog.Warn("watch import revive failed", "device", code, "error", uerr)
				continue
			}
			// 重新入库 = 重新配网/烧录：清掉旧设备凭证，设备下次联网用新 secret 重新登记
			_, _ = tx.Exec(ctx, `DELETE FROM watch_device_secrets WHERE device_id = $1`, exists)
			_, _ = tx.Exec(ctx, `UPDATE watch_device_tokens SET revoked_at = NOW() WHERE device_id = $1 AND revoked_at IS NULL`, exists)
			_, _ = tx.Exec(ctx, `
				INSERT INTO badge_device_lifecycle_logs
					(device_id, action, operation_type, to_status, operator_id, extra_data, created_at)
				VALUES ($1, 'import', 'import', 'pending_acceptance', $2, jsonb_build_object('import_batch_no', $3::text, 'revived', true), NOW())
			`, exists, operatorID, batchNo)
			imported++
			continue
		}
		if err == nil {
			duplicated++
			continue
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		uid := fmt.Sprintf("%s:%s:%s", watchManufacturerCode, appID, code)
		var newID int64
		if err := tx.QueryRow(ctx, `
			INSERT INTO badge_devices (
				manufacturer_id, app_id, device_no, device_uid,
				manufacturer_code, manufacturer_name, hardware_model,
				device_type, status, health_status, position, availability,
				import_batch_no, metadata, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4,
				$5, '灵策', NULLIF($6, ''),
				'watch', 'pending_acceptance', 'unknown', 'warehouse', 'pending_check',
				$7, '{}'::jsonb, NOW(), NOW()
			) RETURNING id
		`, manufacturerID, appID, code, uid, watchManufacturerCode, strings.TrimSpace(req.HardwareModel), batchNo).Scan(&newID); err != nil {
			failed++
			slog.Warn("watch import insert failed", "device", code, "error", err)
			continue
		}
		_, _ = tx.Exec(ctx, `
			INSERT INTO badge_device_lifecycle_logs
				(device_id, action, operation_type, to_status, operator_id, extra_data, created_at)
			VALUES ($1, 'import', 'import', 'pending_acceptance', $2, jsonb_build_object('import_batch_no', $3::text), NOW())
		`, newID, operatorID, batchNo)
		imported++
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"success_count":   imported,
		"duplicate_count": duplicated,
		"failed_count":    failed,
		"import_batch_no": batchNo,
	})
}

type authRequest struct {
	DeviceCode string `json:"device_code"`
	Secret     string `json:"secret"`
}

// Auth 设备认证：device_code + secret → device_token。
// secret 第一次提交时登记（哈希）；以后必须一致。
func (h *Handler) Auth(w http.ResponseWriter, r *http.Request) {
	var req authRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	code := strings.TrimSpace(req.DeviceCode)
	secret := strings.TrimSpace(req.Secret)
	if code == "" || len(secret) < minSecretLen {
		httputil.WriteBadRequest(w, "device_code and secret are required")
		return
	}

	ctx := r.Context()
	var deviceID int64
	var status, position, availability string
	var tenantID, employeeID *int64
	var tenantName, employeeName *string
	err := h.pool.QueryRow(ctx, `
		SELECT id, status, position, availability, tenant_id, tenant_name, employee_id, employee_name
		FROM badge_devices
		WHERE device_no = $1 AND device_type = 'watch' AND deleted_at IS NULL
		LIMIT 1
	`, code).Scan(&deviceID, &status, &position, &availability, &tenantID, &tenantName, &employeeID, &employeeName)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_NOT_REGISTERED", "设备未登记", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}

	hash := hashSecret(secret)
	var stored string
	err = h.pool.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, deviceID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		_, insErr := h.pool.Exec(ctx, `
			INSERT INTO watch_device_secrets (device_id, secret_hash) VALUES ($1, $2)
			ON CONFLICT (device_id) DO NOTHING
		`, deviceID, hash)
		if insErr != nil {
			httputil.WriteInternalError(w, insErr.Error())
			return
		}
		err = h.pool.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, deviceID).Scan(&stored)
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_BAD_SECRET", "设备凭证不匹配", nil)
		return
	}

	token := randomHex(32)
	expires := time.Now().Add(watchTokenTTL)
	// 一次认证只保留一个有效设备 token（旧 token 作废），避免表无限增长。
	_, _ = h.pool.Exec(ctx, `UPDATE watch_device_tokens SET revoked_at = NOW() WHERE device_id = $1 AND revoked_at IS NULL`, deviceID)
	_, err = h.pool.Exec(ctx, `
		INSERT INTO watch_device_tokens (device_id, token_hash, expires_at)
		VALUES ($1, $2, $3)
	`, deviceID, hashSecret(token), expires)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}

	resp := map[string]any{
		"device_token": token,
		"expires_at":   expires.Format(time.RFC3339),
		"device": map[string]any{
			"code": code, "status": status, "position": position, "availability": availability,
		},
		"binding": bindingJSON(tenantID, employeeID, tenantName, employeeName),
	}
	// 上传/分析用的短时 token：绑定后才发；身份=当前绑定员工，额外带 device_id。
	if tenantID != nil && employeeID != nil && h.jwtSecret != "" {
		var sessionVersion int
		_ = h.pool.QueryRow(ctx, `SELECT COALESCE(session_version, 1) FROM employees WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
			*employeeID, *tenantID).Scan(&sessionVersion)
		if sessionVersion > 0 {
			if uploadToken, upExp, uerr := authpkg.GenerateDeviceUploadToken(h.jwtSecret, deviceID, *employeeID, *tenantID, sessionVersion, 24); uerr == nil {
				resp["upload_token"] = uploadToken
				resp["upload_token_expires_at"] = time.Unix(upExp, 0).Format(time.RFC3339)
			}
		}
	}
	httputil.WriteSuccess(w, resp)
}

type heartbeatRequest struct {
	Battery         *int   `json:"battery"`
	Charging        *bool  `json:"charging"`
	WifiRSSI        *int   `json:"wifi_rssi"`
	PendingUploads  *int   `json:"pending_uploads"`
	State           string `json:"state"`
	FirmwareVersion string `json:"firmware_version"`
	Variant         string `json:"variant"`
	StorageFreeMB   *int   `json:"storage_free_mb"`
}

// Heartbeat 设备心跳：记录在线/电量/固件，返回绑定关系与服务器时间。
func (h *Handler) Heartbeat(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_MISSING", "缺少设备 token", nil)
		return
	}
	ctx := r.Context()
	var deviceID int64
	var code, status, position, availability string
	var tenantID, employeeID *int64
	var tenantName, employeeName *string
	var fwVersion string
	err := h.pool.QueryRow(ctx, `
		SELECT d.id, d.device_no, d.status, d.position, d.availability,
		       d.tenant_id, d.tenant_name, d.employee_id, d.employee_name, COALESCE(d.firmware_version, '')
		FROM watch_device_tokens t
		JOIN badge_devices d ON d.id = t.device_id
		WHERE t.token_hash = $1
		  AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > NOW())
		  AND d.device_type = 'watch'
		  AND d.deleted_at IS NULL
		LIMIT 1
	`, hashSecret(token)).Scan(&deviceID, &code, &status, &position, &availability,
		&tenantID, &tenantName, &employeeID, &employeeName, &fwVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_INVALID", "设备 token 无效", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}

	var req heartbeatRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	// 设备读不到电量时会上报 -1：把它当“未知”，不要覆盖已有电量。
	if req.Battery != nil && (*req.Battery < 0 || *req.Battery > 100) {
		req.Battery = nil
	}

	_, _ = h.pool.Exec(ctx, `
		UPDATE badge_devices
		SET last_online_at = NOW(),
		    battery_level = COALESCE($2, battery_level),
		    firmware_version = COALESCE(NULLIF($3, ''), firmware_version),
		    firmware_variant = COALESCE(NULLIF($4, ''), firmware_variant),
		    health_status = CASE WHEN health_status = 'unknown' THEN 'healthy' ELSE health_status END,
		    updated_at = NOW()
		WHERE id = $1
	`, deviceID, req.Battery, strings.TrimSpace(req.FirmwareVersion), strings.ToLower(strings.TrimSpace(req.Variant)))
	_, _ = h.pool.Exec(ctx, `UPDATE watch_device_tokens SET last_used_at = NOW() WHERE token_hash = $1`, hashSecret(token))
	// 兜底：指令已下发、过 90 秒还没等到"这次录音上传"（设备没录/上传失败）→ 判失败；
	// 指令还没被设备取走（设备没心跳）则等 15 分钟再判失败（心跳间隔 120 秒，不能比它短）。
	var staleCheck int64
	if err := h.pool.QueryRow(ctx, `
		SELECT c.id FROM watch_checks c
		LEFT JOIN watch_commands m ON m.id = c.command_id
		WHERE c.device_id = $1 AND c.state = 'pending'
		  AND (
			(m.delivered_at IS NOT NULL AND m.delivered_at < NOW() - INTERVAL '90 seconds')
			OR c.started_at < NOW() - INTERVAL '15 minutes'
		  )
		ORDER BY c.id DESC LIMIT 1
	`, deviceID).Scan(&staleCheck); err == nil {
		EvaluatePendingCheck(ctx, h.pool, deviceID)
	}

	/* 指令队列：过期的标 expired，新的一批标 delivered 并下发 */
	_, _ = h.pool.Exec(ctx, `UPDATE watch_commands SET status = 'expired' WHERE device_id = $1 AND status = 'queued' AND expires_at IS NOT NULL AND expires_at <= NOW()`, deviceID)
	cmds := make([]map[string]any, 0, 8)
	delivered := make([]int64, 0, 8)
	if rows, err := h.pool.Query(ctx, `
		SELECT id, type, payload FROM watch_commands
		WHERE device_id = $1 AND status = 'queued' AND (expires_at IS NULL OR expires_at > NOW())
		ORDER BY id LIMIT 10
	`, deviceID); err == nil {
		for rows.Next() {
			var cid int64
			var typ string
			var payload []byte
			if err := rows.Scan(&cid, &typ, &payload); err != nil {
				continue
			}
			cmds = append(cmds, map[string]any{"id": cid, "type": typ, "payload": json.RawMessage(payload)})
			delivered = append(delivered, cid)
		}
		rows.Close()
	}
	for _, cid := range delivered {
		_, _ = h.pool.Exec(ctx, `UPDATE watch_commands SET status = 'delivered', delivered_at = NOW() WHERE id = $1 AND status = 'queued'`, cid)
	}

	httputil.WriteSuccess(w, map[string]any{
		"server_time": time.Now().Unix(),
		"binding":     bindingJSON(tenantID, employeeID, tenantName, employeeName),
		"device": map[string]any{
			"code": code, "status": status, "position": position, "availability": availability,
		},
		"bound":    tenantID != nil && employeeID != nil,
		"commands": cmds,
		"firmware": h.firmwareManifest(r, fwVersion),
	})
}

// bindingJSON 组装心跳/认证里的绑定关系（bound = 已登记到机构且配给员工）。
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

// ResetDeviceCredential 后台重新烧录设备后清掉设备凭证（secret + token）：
// 设备下次联网用新生成的 secret 重新登记（否则旧 secret 不匹配会一直 409）。
func (h *Handler) ResetDeviceCredential(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != authpkg.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can reset device credential")
		return
	}
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.DeviceCode))
	if code == "" {
		httputil.WriteBadRequest(w, "device_code is required")
		return
	}
	ctx := r.Context()
	var id int64
	err := h.pool.QueryRow(ctx, `
		SELECT id FROM badge_devices WHERE device_no = $1 AND device_type = 'watch' AND deleted_at IS NULL LIMIT 1
	`, code).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteNotFound(w, "device not found")
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if _, err := h.pool.Exec(ctx, `DELETE FROM watch_device_secrets WHERE device_id = $1`, id); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	_, _ = h.pool.Exec(ctx, `UPDATE watch_device_tokens SET revoked_at = NOW() WHERE device_id = $1 AND revoked_at IS NULL`, id)
	httputil.WriteSuccess(w, map[string]any{"ok": true, "device_code": code})
}
