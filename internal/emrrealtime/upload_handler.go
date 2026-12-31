package emrrealtime

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

const (
	uploadMaxFileBytes = 100 * 1024 * 1024
	uploadFormMaxBytes = uploadMaxFileBytes + 4*1024*1024
	uploadMemoryBytes  = 16 * 1024 * 1024
	uploadReadTimeout  = 10 * time.Minute
)

// UploadConsultation 处理新版 EMR「上传录音」：multipart 文件 + 可选患者/就诊参数。
//
// 与实时 Start 相同的权限口径：record.create + ValidateDoctor；不依赖老试用体系。
func (h *Handler) UploadConsultation(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	// 大文件上传需要放宽本次请求的读写超时；全局 Serve 的 30s 超时保持不变。
	if controller := http.NewResponseController(w); controller != nil {
		deadline := time.Now().Add(uploadReadTimeout)
		if err := controller.SetReadDeadline(deadline); err != nil {
			slog.Warn("extend upload read deadline failed", "error", err)
		}
		if err := controller.SetWriteDeadline(deadline); err != nil {
			slog.Warn("extend upload write deadline failed", "error", err)
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, uploadFormMaxBytes)
	if err := r.ParseMultipartForm(uploadMemoryBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "文件过大，请上传 100MB 以内录音", nil)
			return
		}
		httputil.WriteBadRequest(w, "上传表单无效，请使用 multipart/form-data 并携带 file 字段")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	file, fileHeader, err := r.FormFile("file")
	if err != nil {
		httputil.WriteBadRequest(w, "请上传音频文件")
		return
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, uploadMaxFileBytes+1))
	if err != nil {
		httputil.WriteInternalError(w, "读取文件失败")
		return
	}
	if int64(len(payload)) > uploadMaxFileBytes {
		httputil.WriteBadRequest(w, "文件过大，请上传 100MB 以内录音")
		return
	}
	validation, err := recording.ValidateUploadAudioFile(fileHeader, payload, uploadMaxFileBytes)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}

	customerID, err := parseOptionalPositiveInt(r.FormValue("customer_id"))
	if err != nil {
		httputil.WriteBadRequest(w, "customer_id 无效")
		return
	}
	departmentID, err := parseOptionalPositiveInt(r.FormValue("department_id"))
	if err != nil {
		httputil.WriteBadRequest(w, "department_id 无效")
		return
	}
	if raw := strings.TrimSpace(r.FormValue("duration_seconds")); raw != "" {
		if value, parseErr := strconv.Atoi(raw); parseErr != nil || value <= 0 {
			httputil.WriteBadRequest(w, "duration_seconds 无效")
			return
		}
	}

	result, err := h.service.UploadConsultation(r.Context(), tenantID, claims.UserID, access, UploadConsultationRequest{
		ClientRequestID:   strings.TrimSpace(r.FormValue("client_request_id")),
		CustomerID:        customerID,
		VisitType:         strings.TrimSpace(r.FormValue("visit_type")),
		DepartmentID:      departmentID,
		TemplateVersionID: strings.TrimSpace(r.FormValue("template_version_id")),
		FileName:          strings.TrimSpace(fileHeader.Filename),
		MIMEType:          validation.ContentType,
		Extension:         validation.Extension,
		DurationSeconds:   validation.DurationSeconds,
		Payload:           payload,
	})
	if err != nil {
		var workerErr *UploadWorkerUnavailableError
		if errors.As(err, &workerErr) {
			httputil.WriteError(w, http.StatusServiceUnavailable, "WORKER_UNAVAILABLE", "录音已上传，但分析服务暂不可用，请稍后在接诊记录查看", map[string]any{
				"recording_id": workerErr.RecordingID,
				"encounter_id": workerErr.EncounterID,
			})
			return
		}
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func parseOptionalPositiveInt(raw string) (*int64, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return nil, errors.New("invalid positive integer")
	}
	return &parsed, nil
}
