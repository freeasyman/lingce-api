// selftest.go 检测的自测录音上传：独立于正式录音，不写 recordings、不进转写/分享/业绩；
// 记到当前 pending 检测上并立即走唯一结算点。

package watch

import (
	"io"
	"net/http"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 未绑定设备也能验，所以用设备 token（Bearer）直接收一段测试音频；
// 只证明“这次自测的录音真的传上来了”，不写正式录音、不进转写/分享/业绩。

// UploadSelfTestAudio 接收自测录音：记到当前 pending 检测上，并立即走唯一结算点。
func (h *Handler) UploadSelfTestAudio(w http.ResponseWriter, r *http.Request) {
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
		SET test_uploaded = true, test_uploaded_at = NOW(),
		    checks = checks || jsonb_build_object('test_audio_bytes', $2::bigint)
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
	pass, checks, evaluated := settlePendingCheck(r.Context(), h.pool, deviceID)
	httputil.WriteSuccess(w, map[string]any{"ok": true, "check": evaluated, "pass": pass, "checks": checks, "bytes": n})
}
