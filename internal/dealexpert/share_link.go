package dealexpert

import (
	"context"
	"crypto/rand"
	"strings"
	"time"
)

// shareLinkTTL 是“手机扫码看全文”的短链有效期：1 天（D-36）；推送链接仍保留 7 天。
const shareLinkTTL = 24 * time.Hour

// SetShareLinkBase 设置短链前缀（如 https://khgl.xyz/s）。空值表示不给分析响应附带分享链接。
func (h *Handler) SetShareLinkBase(base string) {
	if h != nil {
		h.shareLinkBase = strings.TrimRight(strings.TrimSpace(base), "/")
	}
}

// shareURLFor 给一条录音返回可扫码打开 H5 的短链；已有未过期短链则复用，
// 没有就按录音的咨询师身份新建一条。生成失败返回空串（不影响分析响应本身）。
func (h *Handler) shareURLFor(ctx context.Context, tenantID, recordingID int64) string {
	if h == nil || h.shareLinkBase == "" || tenantID <= 0 || recordingID <= 0 {
		return ""
	}
	var code string
	err := h.pool.QueryRow(ctx, `
		SELECT code FROM deal_short_links
		WHERE tenant_id = $1 AND recording_id = $2 AND expires_at > NOW()
		ORDER BY created_at DESC LIMIT 1
	`, tenantID, recordingID).Scan(&code)
	if err == nil && code != "" {
		return h.shareLinkBase + "/" + code
	}

	var employeeID int64
	_ = h.pool.QueryRow(ctx, `
		SELECT COALESCE(employee_id, 0) FROM recordings
		WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL
	`, recordingID, tenantID).Scan(&employeeID)
	if employeeID <= 0 {
		return ""
	}
	for attempt := 0; attempt < 6; attempt++ {
		c := newShareCode()
		_, insErr := h.pool.Exec(ctx, `
			INSERT INTO deal_short_links (code, tenant_id, recording_id, employee_id, expires_at)
			VALUES ($1,$2,$3,$4,$5)
		`, c, tenantID, recordingID, employeeID, time.Now().Add(shareLinkTTL))
		if insErr == nil {
			return h.shareLinkBase + "/" + c
		}
	}
	return ""
}

var shareCodeFirst = []byte("ABCDEFGHJKLMNPQRSTUVWXYZ")
var shareCodeRest = []byte("ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789")

// newShareCode 生成 16 位短链码（首位英文，其余字母数字）；D-36 决策。
func newShareCode() string {
	buf := make([]byte, 16)
	first := make([]byte, 1)
	if _, err := rand.Read(first); err == nil {
		buf[0] = shareCodeFirst[int(first[0])%len(shareCodeFirst)]
	} else {
		buf[0] = 'A'
	}
	rest := make([]byte, 15)
	if _, err := rand.Read(rest); err != nil {
		for i := range rest {
			rest[i] = '0'
		}
	}
	for i := 0; i < 15; i++ {
		buf[i+1] = shareCodeRest[int(rest[i])%len(shareCodeRest)]
	}
	return string(buf)
}
