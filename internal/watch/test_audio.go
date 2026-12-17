package watch

import (
	"io"
	"net/http"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// UploadTestAudio 接收"检测（验收）"的测试录音：
// 未绑定设备还没有上传 token，所以这里用设备 token（Bearer）直接收一段测试音频；
// 只确认"这次测试的录音真的传上来了"，不写正式录音（不占业绩/客户归属）。
func (h *Handler) UploadTestAudio(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_MISSING", "缺少设备 token", nil)
		return
	}
	deviceID, err := h.deviceIDByToken(r, token)
	if err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_INVALID", "设备 token 无效", nil)
		return
	}
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		httputil.WriteBadRequest(w, "invalid multipart form")
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		httputil.WriteBadRequest(w, "缺少测试录音文件（file 字段）")
		return
	}
	defer f.Close()
	n, _ := io.Copy(io.Discard, io.LimitReader(f, 8<<20))
	// 只有当前有 pending 检测时才记这笔上传证据。
	tag, err := h.pool.Exec(r.Context(), `
		UPDATE watch_checks
		SET test_uploaded = true, test_uploaded_at = NOW(), checks = checks || jsonb_build_object('test_audio_bytes', $2::bigint)
		WHERE id = (SELECT id FROM watch_checks WHERE device_id = $1 AND state = 'pending' ORDER BY id DESC LIMIT 1)
	`, deviceID, n)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteSuccess(w, map[string]any{"ok": true, "check": false, "bytes": n})
		return
	}
	// 传上来了就立即结算这次检测（在线/电量/固件 + 这次录音上传），
	// 结果随上传响应返回，手表可以直接显示"检测通过/失败"。
	pass, checks, evaluated := EvaluatePendingCheck(r.Context(), h.pool, deviceID)
	httputil.WriteSuccess(w, map[string]any{"ok": true, "check": evaluated, "pass": pass, "checks": checks, "bytes": n})
}
