// provision.go 设备登记 / 认证 / 导入 / 凭证：所有“新设备进台账”和“设备凭证”的规则只写在这里。
//
// 台账无 → 新建（待验收/仓库/待检测/未分配）；
// 台账有但已软删 → 复活（清删除标记、重置、清旧凭证）；
// 台账有且未删 → 重复，不动。
// 凭证：设备 secret 只在登记时认领/校验；设备 token 由认证发放；上传 token 只在绑定后下发。

package watch

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	authpkg "github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

//
//	台账无 → 新建（待验收/仓库/待检测/未分配）
//	台账有但已软删 → 复活（清删除标记、重置、清旧凭证）
//	台账有且未删 → 重复，不动
//
// 凭证：设备 secret 只在登记时认领/校验；设备 token 由认证发放；上传 token 只在绑定后下发。

// deviceCodePattern 是我方手表设备码格式（MAC 派生：LCW-XXXXXX-XXXXXX）。
var deviceCodePattern = regexp.MustCompile(`^LCW-[0-9A-Fa-f]{6}-[0-9A-Fa-f]{6}$`)

// rowQuerier 是 pool 和 tx 都满足的最小查询接口（同一条规则在事务内外复用）。
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// watchDevice 是台账里一台手表的登记态。
type watchDevice struct {
	ID           int64
	Deleted      bool
	Status       string
	Position     string
	Availability string
	TenantID     *int64
	TenantName   *string
	EmployeeID   *int64
	EmployeeName *string
}

// findWatchDevice 按设备码找（含已删除的，优先未删除）；没有返回 pgx.ErrNoRows。
func findWatchDevice(ctx context.Context, q rowQuerier, code string) (*watchDevice, error) {
	var d watchDevice
	err := q.QueryRow(ctx, `
		SELECT id, deleted_at IS NOT NULL, status, position, availability,
		       tenant_id, tenant_name, employee_id, employee_name
		FROM badge_devices
		WHERE device_no = $1 AND device_type = 'watch'
		ORDER BY (deleted_at IS NULL) DESC, id DESC
		LIMIT 1
	`, code).Scan(&d.ID, &d.Deleted, &d.Status, &d.Position, &d.Availability,
		&d.TenantID, &d.TenantName, &d.EmployeeID, &d.EmployeeName)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// watchManufacturer 取（没有就建）"lingce" 厂家行，返回 (id, app_id)。
func (h *Handler) watchManufacturer(ctx context.Context) (int64, string, error) {
	var id int64
	var appID string
	err := h.pool.QueryRow(ctx, `
		SELECT id, COALESCE(NULLIF(TRIM(app_id), ''), '') FROM badge_manufacturers WHERE code = $1 LIMIT 1
	`, watchManufacturerCode).Scan(&id, &appID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = h.pool.QueryRow(ctx, `
			INSERT INTO badge_manufacturers (code, name, app_id, auth_type, status)
			VALUES ($1, '灵策', 'lingce-watch', 'none', 'enabled')
			RETURNING id, app_id
		`, watchManufacturerCode).Scan(&id, &appID)
	}
	if err != nil {
		return 0, "", err
	}
	if appID == "" {
		appID = "lingce-watch"
	}
	return id, appID, nil
}

// provisionWatchInTx 是“新设备进台账”的唯一规则，返回 (设备 id, created|revived|duplicate, error)。
func provisionWatchInTx(ctx context.Context, tx pgx.Tx, manufacturerID int64, appID, code, hwModel, batchNo string, operatorID int64, action, source string) (int64, string, error) {
	dev, err := findWatchDevice(ctx, tx, code)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, "", err
	}
	if err == nil && !dev.Deleted {
		return dev.ID, "duplicate", nil
	}
	if err == nil && dev.Deleted {
		if _, err := tx.Exec(ctx, `
			UPDATE badge_devices
			SET deleted_at = NULL, manufacturer_id = $2, app_id = $3, manufacturer_code = $4,
			    manufacturer_name = '灵策',
			    hardware_model = COALESCE(NULLIF($5, ''), hardware_model),
			    device_type = 'watch', status = 'pending_acceptance', health_status = 'unknown',
			    position = 'warehouse', availability = 'pending_check',
			    tenant_id = NULL, tenant_name = NULL, employee_id = NULL, employee_name = NULL,
			    import_batch_no = COALESCE(NULLIF($6, ''), import_batch_no), updated_at = NOW()
			WHERE id = $1
		`, dev.ID, manufacturerID, appID, watchManufacturerCode, strings.TrimSpace(hwModel), strings.TrimSpace(batchNo)); err != nil {
			return 0, "", err
		}
		if err := clearDeviceCredentialInTx(ctx, tx, dev.ID); err != nil {
			return 0, "", err
		}
		if err := writeProvisionLog(ctx, tx, dev.ID, operatorID, action, source, batchNo, true); err != nil {
			return 0, "", err
		}
		return dev.ID, "revived", nil
	}
	uid := fmt.Sprintf("%s:%s:%s", watchManufacturerCode, appID, code)
	var id int64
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
	`, manufacturerID, appID, code, uid, watchManufacturerCode, strings.TrimSpace(hwModel), strings.TrimSpace(batchNo)).Scan(&id); err != nil {
		return 0, "", err
	}
	if err := writeProvisionLog(ctx, tx, id, operatorID, action, source, batchNo, false); err != nil {
		return 0, "", err
	}
	return id, "created", nil
}

// clearDeviceCredentialInTx 清掉设备的旧凭证（secret + 设备 token）。
func clearDeviceCredentialInTx(ctx context.Context, tx pgx.Tx, deviceID int64) error {
	if _, err := tx.Exec(ctx, `DELETE FROM watch_device_secrets WHERE device_id = $1`, deviceID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE watch_device_tokens SET revoked_at = NOW() WHERE device_id = $1 AND revoked_at IS NULL`, deviceID)
	return err
}

// writeProvisionLog 写一条“设备进入台账”的生命周期日志。
func writeProvisionLog(ctx context.Context, tx pgx.Tx, deviceID, operatorID int64, action, source, batchNo string, revived bool) error {
	extra := map[string]any{"source": source}
	if batchNo != "" {
		extra["import_batch_no"] = batchNo
	}
	if revived {
		extra["revived"] = true
	}
	data, _ := json.Marshal(extra)
	_, err := tx.Exec(ctx, `
		INSERT INTO badge_device_lifecycle_logs
			(device_id, action, operation_type, to_status, operator_id, extra_data, created_at)
		VALUES ($1, $2, $2, 'pending_acceptance', $3, $4::jsonb, NOW())
	`, deviceID, action, operatorID, string(data))
	return err
}

// Import 手工导入手表设备码（兜底路径；主路径是 USB 发现 / 首次联网登记）。
func (h *Handler) Import(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != authpkg.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can import watch devices")
		return
	}
	var req struct {
		Devices       []string `json:"devices"`
		HardwareModel string   `json:"hardware_model"`
		ImportBatchNo string   `json:"import_batch_no"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if len(req.Devices) == 0 {
		httputil.WriteBadRequest(w, "devices is required")
		return
	}
	ctx := r.Context()
	manufacturerID, appID, err := h.watchManufacturer(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	batchNo := strings.TrimSpace(req.ImportBatchNo)
	if batchNo == "" {
		batchNo = "watch-" + time.Now().Format("20060102150405")
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	imported, duplicated, failed := 0, 0, 0
	for _, raw := range req.Devices {
		code := strings.TrimSpace(raw)
		if code == "" {
			failed++
			continue
		}
		if !deviceCodePattern.MatchString(strings.ToUpper(code)) {
			slog.Warn("watch import: bad device code", "device", code)
			failed++
			continue
		}
		_, res, perr := provisionWatchInTx(ctx, tx, manufacturerID, appID, strings.ToUpper(code),
			req.HardwareModel, batchNo, claims.UserID, "import", "manual")
		if perr != nil {
			slog.Warn("watch import failed", "device", code, "error", perr)
			failed++
			continue
		}
		if res == "duplicate" {
			duplicated++
			continue
		}
		imported++
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"success_count": imported, "duplicate_count": duplicated,
		"failed_count": failed, "import_batch_no": batchNo,
	})
}

// Register 设备首次联网登记：
//   - 格式必须是我方设备码；不在台账 → 建一条待验收/未分配；
//   - 台账里已有（含软删复活）→ 幂等：没登记 secret 就认领，已登记必须一致（不一致 409）；
//   - 只登记不绑定。
func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceCode    string `json:"device_code"`
		Secret        string `json:"secret"`
		HardwareModel string `json:"hardware_model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.DeviceCode))
	secret := strings.TrimSpace(req.Secret)
	if !deviceCodePattern.MatchString(code) {
		httputil.WriteBadRequest(w, "device_code 格式不对")
		return
	}
	if len(secret) < minSecretLen {
		httputil.WriteBadRequest(w, "secret is required")
		return
	}
	ctx := r.Context()
	manufacturerID, appID, err := h.watchManufacturer(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	id, res, err := provisionWatchInTx(ctx, tx, manufacturerID, appID, code, req.HardwareModel, "", 0, "register", "device")
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	// secret：没登记就认领（新建/复活/首次）；已登记必须一致。
	hash := hashSecret(secret)
	var stored string
	err = tx.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, id).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `INSERT INTO watch_device_secrets (device_id, secret_hash) VALUES ($1, $2)`, id, hash); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
	} else if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	} else if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 {
		httputil.WriteError(w, http.StatusConflict, "WATCH_SECRET_MISMATCH", "该设备已被登记过，凭证不一致", nil)
		return
	}
	dev, err := findWatchDevice(ctx, tx, code)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"registered": true, "created": res != "duplicate",
		"device":  map[string]any{"code": code, "status": dev.Status, "position": dev.Position, "availability": dev.Availability},
		"binding": bindingJSON(dev.TenantID, dev.EmployeeID, dev.TenantName, dev.EmployeeName),
	})
}

// Auth 设备认证：device_code + secret → device_token。
// 只校验已登记的 secret（由 Register 认领）；不在这里认领。
func (h *Handler) Auth(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceCode string `json:"device_code"`
		Secret     string `json:"secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.DeviceCode))
	secret := strings.TrimSpace(req.Secret)
	if code == "" || len(secret) < minSecretLen {
		httputil.WriteBadRequest(w, "device_code and secret are required")
		return
	}
	ctx := r.Context()
	dev, err := findWatchDevice(ctx, h.pool, code)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && dev.Deleted) {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_NOT_REGISTERED", "设备未登记", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	var stored string
	err = h.pool.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, dev.ID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_NOT_REGISTERED", "设备还未登记凭证", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hashSecret(secret))) != 1 {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_BAD_SECRET", "设备凭证不匹配", nil)
		return
	}

	token := randomHex(32)
	expires := time.Now().Add(watchTokenTTL)
	// 一次认证只保留一个有效设备 token（旧 token 作废）。
	if _, err := h.pool.Exec(ctx, `UPDATE watch_device_tokens SET revoked_at = NOW() WHERE device_id = $1 AND revoked_at IS NULL`, dev.ID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO watch_device_tokens (device_id, token_hash, expires_at) VALUES ($1, $2, $3)
	`, dev.ID, hashSecret(token), expires); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	resp := map[string]any{
		"device_token": token,
		"expires_at":   expires.Format(time.RFC3339),
		"device": map[string]any{
			"code": code, "status": dev.Status, "position": dev.Position, "availability": dev.Availability,
		},
		"binding": bindingJSON(dev.TenantID, dev.EmployeeID, dev.TenantName, dev.EmployeeName),
	}
	// 上传/分析用的短时 token：绑定后才发；身份=当前绑定员工，额外带 device_id。
	if dev.TenantID != nil && dev.EmployeeID != nil && h.jwtSecret != "" {
		var sessionVersion int
		_ = h.pool.QueryRow(ctx, `SELECT COALESCE(session_version, 1) FROM employees WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
			*dev.EmployeeID, *dev.TenantID).Scan(&sessionVersion)
		if sessionVersion > 0 {
			if uploadToken, upExp, uerr := authpkg.GenerateDeviceUploadToken(h.jwtSecret, dev.ID, *dev.EmployeeID, *dev.TenantID, sessionVersion, 24); uerr == nil {
				resp["upload_token"] = uploadToken
				resp["upload_token_expires_at"] = time.Unix(upExp, 0).Format(time.RFC3339)
			}
		}
	}
	httputil.WriteSuccess(w, resp)
}

// ResetDeviceCredential 恢复出厂/重配：清掉设备凭证（secret + 设备 token）。
// 只在“发货前刷正式版、清配置”时由后台调用；设备下次联网用新 secret 重新登记。
func (h *Handler) ResetDeviceCredential(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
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
	dev, err := findWatchDevice(ctx, h.pool, code)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && dev.Deleted) {
		httputil.WriteNotFound(w, "device not found")
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(ctx)
	if err := clearDeviceCredentialInTx(ctx, tx, dev.ID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"ok": true, "device_code": code})
}
