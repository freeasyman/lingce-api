package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// CheckDevice 是一键检测：先看在不在线（不在线直接判失败），在线就下发录音测试指令；
// 设备录制 5 秒上传并 ACK 后，AckCommand 会自动完成评估并写结果。
// 评估项：在线（15 分钟内）+ 电量 ≥ 20% + 有固件版本 + 最近一次录音测试 success。
func (h *Handler) CheckDevice(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can check watch device")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	ctx := r.Context()
	var position string
	var online bool
	err = h.pool.QueryRow(ctx, `
		SELECT position, COALESCE(last_online_at > NOW() - INTERVAL '15 minutes', false)
		FROM badge_devices
		WHERE id = $1 AND device_type = 'watch' AND deleted_at IS NULL
	`, deviceID).Scan(&position, &online)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteNotFound(w, "watch device not found")
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if online {
		// 在线：下发录音测试，等设备心跳取走 → 录 5 秒 → 上传 → ACK，由 AckCommand 完成评估。
		var cmdID int64
		if err := h.pool.QueryRow(ctx, `
			INSERT INTO watch_commands (device_id, type, payload, status, created_by, expires_at)
			VALUES ($1, 'record_test', '{}'::jsonb, 'queued', $2, NOW() + INTERVAL '5 minutes')
			RETURNING id
		`, deviceID, claims.UserID).Scan(&cmdID); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		result, _ := json.Marshal(map[string]any{"pending": true, "command_id": cmdID})
		_, _ = h.pool.Exec(ctx, `
			UPDATE badge_devices
			SET health_check_result = $2::jsonb, last_check_at = NOW(), updated_at = NOW()
			WHERE id = $1
		`, deviceID, string(result))
		httputil.WriteSuccess(w, map[string]any{"pending": true, "command_id": cmdID})
		return
	}
	// 离线：不用等，直接评估（录音测试项看最近一次结果）。
	pass, checks, availability, err := h.evaluateWatch(ctx, deviceID, position)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"pass": pass, "pending": false, "checks": checks, "availability": availability})
}

// evaluateWatch 汇总 4 项并写回台账；供检测（离线）和指令 ACK（录音测试完成）两处调用。
func (h *Handler) evaluateWatch(ctx context.Context, deviceID int64, position string) (bool, map[string]any, string, error) {
	var availability string
	var online bool
	var battery *int
	var firmware string
	err := h.pool.QueryRow(ctx, `
		SELECT availability,
		       COALESCE(last_online_at > NOW() - INTERVAL '15 minutes', false),
		       battery_level, COALESCE(firmware_version, '')
		FROM badge_devices
		WHERE id = $1 AND device_type = 'watch' AND deleted_at IS NULL
	`, deviceID).Scan(&availability, &online, &battery, &firmware)
	if err != nil {
		return false, nil, "", err
	}
	// 录音测试：最近一次 record_test 指令必须 acked（失败/还在排队都不算）。
	var testStatus string
	var testOK bool
	err = h.pool.QueryRow(ctx, `
		SELECT status FROM watch_commands
		WHERE device_id = $1 AND type = 'record_test'
		ORDER BY id DESC LIMIT 1
	`, deviceID).Scan(&testStatus)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, nil, "", err
	}
	testOK = testStatus == "acked"
	batteryOK := battery != nil && *battery >= 20
	firmwareOK := firmware != ""
	pass := online && batteryOK && firmwareOK && testOK

	checks := map[string]any{
		"online": online, "battery_ok": batteryOK, "battery": battery,
		"firmware_ok": firmwareOK, "firmware_version": firmware,
		"recording_test_ok": testOK, "recording_test_status": testStatus,
		"checked_at": time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	result, _ := json.Marshal(map[string]any{"pass": pass, "checks": checks})
	healthStatus := "warning"
	if pass {
		healthStatus = "healthy"
	}
	newAvailability := availability
	if position == "warehouse" {
		if pass {
			newAvailability = "available"
		} else {
			newAvailability = "pending_check"
		}
	}
	_, err = h.pool.Exec(ctx, `
		UPDATE badge_devices
		SET health_status = $2,
		    health_check_result = $3::jsonb,
		    last_check_at = NOW(),
		    availability = $4,
		    updated_at = NOW()
		WHERE id = $1
	`, deviceID, healthStatus, string(result), newAvailability)
	if err != nil {
		return false, nil, "", err
	}
	return pass, checks, newAvailability, nil
}

var _ = fmt.Sprintf
