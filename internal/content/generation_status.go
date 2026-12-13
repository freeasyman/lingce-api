package content

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// GenerationStatus 是出图进度的"瘦查询"：只回状态与张数，不回正文。
// 轮询用它替代整条内容（5KB → 几十字节）。
type GenerationStatus struct {
	Status    string `json:"status"`
	ShotIndex int    `json:"shot_index"`
	Done      int    `json:"done"`
	Total     int    `json:"total"`
}

func (s *Store) getGenerationStatus(ctx context.Context, tenantID, id int64) (*GenerationStatus, error) {
	if s == nil || s.pool == nil {
		return &GenerationStatus{}, nil
	}
	var st *string
	var shot *int
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT generation_status, generation_shot_index, COALESCE(images, '[]'::jsonb)
		FROM content_items WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&st, &shot, &raw)
	if err != nil {
		return nil, err
	}
	out := &GenerationStatus{}
	if st != nil {
		out.Status = *st
	}
	if shot != nil {
		out.ShotIndex = *shot
	}
	var imgs []string
	_ = json.Unmarshal(raw, &imgs)
	out.Total = len(imgs)
	for _, u := range imgs {
		if u != "" {
			out.Done++
		}
	}
	return out, nil
}

// GenerationStatusHandler GET /content-items/{id}/generation-status
func (h *Handler) GenerationStatusHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	st, err := h.service.store.getGenerationStatus(r.Context(), tenantID, id)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, st)
}

// GenerationStreamHandler GET /content-items/{id}/generation-stream (SSE)
// 服务端自己看 DB，状态/张数有变化就推一条；状态清空后推最后一条并关闭。
func (h *Handler) GenerationStreamHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httputil.WriteBadRequest(w, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	send := func(st *GenerationStatus) {
		b, _ := json.Marshal(st)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	last := ""
	deadline := time.Now().Add(15 * time.Minute)
	for {
		st, err := h.service.store.getGenerationStatus(r.Context(), tenantID, id)
		if err != nil {
			return
		}
		key := fmt.Sprintf("%s|%d|%d|%d", st.Status, st.ShotIndex, st.Done, st.Total)
		if key != last {
			last = key
			send(st)
		}
		if st.Status == "" {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(1 * time.Second):
		}
		if time.Now().After(deadline) {
			return
		}
	}
}
