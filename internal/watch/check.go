// check.go 检测（验收）流程：点检测 → pending + record_test 指令 → 设备录 5 秒 → 自测上传 →
// 唯一结算点 settlePendingCheck → passed/failed。评估四项：在线 / 电量 / 固件版本已登记 / 这次自测录音上传。

package watch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//
//	点检测 → watch_checks(pending) + record_test 指令 → 设备心跳取指令 → 录 5 秒 →
//	自测上传（selftest.go）→ settlePendingCheck（唯一结算点）→ passed / failed
//
// 评估四项：在线（15 分钟）/ 电量（≥20%）/ 固件版本已登记 / 这次自测录音真的上传。
// 超时（指令已下发 90 秒未上传、指令未被取走 15 分钟）同样走 settlePendingCheck 结算为失败。

// CheckDevice 是一键检测入口（管理员）。
func (h *Handler) CheckDevice(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
		httputil.WriteForbidden(w, "only admin can check watch device")
		return
	}
	deviceID, err := pathID(r, "id")
	if err != nil {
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

	// 幂等：上一个检测还在 pending 就直接返回它。
	var pendingID, pendingCmd int64
	if err := h.pool.QueryRow(ctx, `
		SELECT id, COALESCE(command_id, 0) FROM watch_checks
		WHERE device_id = $1 AND state = 'pending'
		ORDER BY id DESC LIMIT 1
	`, deviceID).Scan(&pendingID, &pendingCmd); err == nil {
		httputil.WriteSuccess(w, map[string]any{"pending": true, "check_id": pendingID, "command_id": pendingCmd})
		return
	}

	if !online {
		// 离线：不排队，直接落一次失败检测（原因：不在线）。
		checks := map[string]any{"online": false, "online_window_minutes": 15}
		pass, evalChecks, availability, err := h.evaluateWatch(ctx, deviceID, position, checks, false)
		if err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		httputil.WriteSuccess(w, map[string]any{"pending": false, "pass": pass, "checks": evalChecks, "availability": availability})
		return
	}

	// 在线：建 pending 检测 + 下录音测试指令。
	operatorID := adminUserID(r)
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(ctx)
	var cmdID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO watch_commands (device_id, type, payload, status, created_by, expires_at)
		VALUES ($1, 'record_test', '{}'::jsonb, 'queued', $2, NOW() + INTERVAL '5 minutes')
		RETURNING id
	`, deviceID, operatorID).Scan(&cmdID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	var checkID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO watch_checks (device_id, state, command_id, created_by)
		VALUES ($1, 'pending', $2, $3) RETURNING id
	`, deviceID, cmdID, operatorID).Scan(&checkID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	result, _ := json.Marshal(map[string]any{"pending": true, "command_id": cmdID, "check_id": checkID})
	if _, err := tx.Exec(ctx, `
		UPDATE badge_devices
		SET health_check_result = $2::jsonb, last_check_at = NOW(), updated_at = NOW()
		WHERE id = $1
	`, deviceID, string(result)); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"pending": true, "check_id": checkID, "command_id": cmdID})
}

// settleStaleCheck 检测超时结算（心跳里调用）：指令已下发 90 秒未上传、
// 或指令没被取走 15 分钟 → 结算为失败。
func (h *Handler) settleStaleCheck(ctx context.Context, deviceID int64) {
	var stale int64
	if err := h.pool.QueryRow(ctx, `
		SELECT c.id FROM watch_checks c
		LEFT JOIN watch_commands m ON m.id = c.command_id
		WHERE c.device_id = $1 AND c.state = 'pending'
		  AND (
			(m.delivered_at IS NOT NULL AND m.delivered_at < NOW() - INTERVAL '90 seconds')
			OR c.started_at < NOW() - INTERVAL '15 minutes'
		  )
		ORDER BY c.id DESC LIMIT 1
	`, deviceID).Scan(&stale); err == nil {
		settlePendingCheck(ctx, h.pool, deviceID)
	}
}

// EvaluatePendingCheck 供“正式录音上传完成”的回调调用（main.go 的 hook）：
// 把 pending 检测结算掉。返回 (是否通过, 检查项, 是否有检测被结算)。
func EvaluatePendingCheck(ctx context.Context, pool *pgxpool.Pool, deviceID int64) (bool, map[string]any, bool) {
	return settlePendingCheck(ctx, pool, deviceID)
}

// settlePendingCheck 唯一的检测结算点：把 pending 检测按四项评估，写回检测与台账。
func settlePendingCheck(ctx context.Context, pool *pgxpool.Pool, deviceID int64) (bool, map[string]any, bool) {
	if pool == nil || deviceID <= 0 {
		return false, nil, false
	}
	h := &Handler{pool: pool}
	var checkID int64
	var startedAt time.Time
	var testUploaded bool
	err := pool.QueryRow(ctx, `
		SELECT id, started_at, test_uploaded FROM watch_checks
		WHERE device_id = $1 AND state = 'pending'
		ORDER BY id DESC LIMIT 1
	`, deviceID).Scan(&checkID, &startedAt, &testUploaded)
	if err != nil {
		return false, nil, false
	}
	// 这次检测开始后，设备确实上传过自测录音吗？（已绑定设备走正式录音上传时用 recordings 兜底。）
	uploaded := testUploaded
	if !uploaded {
		_ = pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM recordings
				WHERE device_id = $1 AND created_at >= $2 AND deleted_at IS NULL
			)
		`, deviceID, startedAt).Scan(&uploaded)
	}
	var position string
	_ = pool.QueryRow(ctx, `SELECT position FROM badge_devices WHERE id = $1`, deviceID).Scan(&position)
	base := map[string]any{"uploaded": uploaded}
	_, checks, _, err := h.evaluateWatch(ctx, deviceID, position, base, true)
	if err != nil {
		return false, nil, false
	}
	state := "failed"
	pass := false
	if p, _ := checks["_pass"].(bool); p {
		state = "passed"
		pass = true
	}
	checksJSON, _ := json.Marshal(checks)
	_, _ = pool.Exec(ctx, `
		UPDATE watch_checks SET state = $2, finished_at = NOW(), checks = $3::jsonb
		WHERE id = $1 AND state = 'pending'
	`, checkID, state, string(checksJSON))
	return pass, checks, true
}

// evaluateWatch 汇总四项并写回台账；extra 里的键会并入 checks（比如 uploaded）。
func (h *Handler) evaluateWatch(ctx context.Context, deviceID int64, position string, extra map[string]any, includeUpload bool) (bool, map[string]any, string, error) {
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
	checks := map[string]any{}
	for k, v := range extra {
		checks[k] = v
	}
	if _, has := checks["online"]; !has {
		checks["online"] = online
	}
	batteryOK := battery != nil && *battery >= 20
	checks["battery"] = battery
	checks["battery_ok"] = batteryOK
	// 版本控制：设备上报的版本必须是后台固件表里登记过的版本（测试版/正式版都算）。
	firmwareOK := false
	if firmware != "" {
		var known int
		if err := h.pool.QueryRow(ctx, `SELECT COUNT(1) FROM watch_firmware WHERE version = $1`, firmware).Scan(&known); err == nil && known > 0 {
			firmwareOK = true
		}
	}
	checks["firmware_ok"] = firmwareOK
	checks["firmware_version"] = firmware
	if includeUpload {
		up, _ := checks["uploaded"].(bool)
		checks["recording_test_ok"] = up
	}
	checks["checked_at"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")

	pass := online && batteryOK && firmwareOK && checks["recording_test_ok"] == true
	checks["_pass"] = pass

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
