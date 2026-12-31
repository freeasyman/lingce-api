package emrrealtime

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrinput"
	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrrecord"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/freeasyman/lingce-api/internal/recording"
	ossutil "github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/google/uuid"
)

// UploadConsultationRequest 是新版 EMR「上传录音」的完整入参（文件校验已在 Handler 完成）。
type UploadConsultationRequest struct {
	ClientRequestID   string
	CustomerID        *int64
	VisitType         string
	DepartmentID      *int64
	TemplateVersionID string
	FileName          string
	MIMEType          string
	Extension         string
	DurationSeconds   int
	Payload           []byte
}

// UploadConsultationResponse 返回本次上传接诊的完整标识。
type UploadConsultationResponse struct {
	EncounterID     int64          `json:"encounter_id"`
	RecordID        string         `json:"record_id,omitempty"`
	RecordingID     int64          `json:"recording_id"`
	PatientID       *int64         `json:"patient_id,omitempty"`
	PatientName     string         `json:"patient_name,omitempty"`
	PatientSnapshot map[string]any `json:"patient_snapshot,omitempty"`
	AnalysisStatus  string         `json:"analysis_status"`
}

// UploadWorkerUnavailableError 表示录音已经入库，但 worker 入队失败。
type UploadWorkerUnavailableError struct {
	RecordingID int64
	EncounterID int64
	Err         error
}

func (e *UploadWorkerUnavailableError) Error() string {
	if e == nil {
		return "录音已上传，但分析服务暂不可用"
	}
	return fmt.Sprintf("录音已上传，但分析服务暂不可用：%v", e.Err)
}

func (e *UploadWorkerUnavailableError) Unwrap() error { return e.Err }

// UploadConsultation 与实时 Start 共用同一套「患者 → 模板 → 就诊/病历草稿」规则，
// 区别只是音频来自上传文件：创建 encounter/草稿、OSS 上传、录音入库入队。
func (s *Service) UploadConsultation(ctx context.Context, tenantID, actorID int64, access *emrpermission.Access, req UploadConsultationRequest) (*UploadConsultationResponse, error) {
	if err := s.store.ValidateDoctor(ctx, tenantID, actorID); err != nil {
		return nil, err
	}
	if req.CustomerID != nil && *req.CustomerID <= 0 {
		return nil, fmt.Errorf("customer_id 无效")
	}
	if req.DepartmentID != nil && !access.CanRecord(actorID, req.DepartmentID) {
		return nil, fmt.Errorf("emr record access denied")
	}
	visitType := strings.TrimSpace(req.VisitType)
	if visitType == "" {
		visitType = "初诊"
	}
	if visitType != "初诊" && visitType != "复诊" {
		return nil, fmt.Errorf("visit_type 仅支持初诊或复诊")
	}
	documentType := "门诊病历"
	clientRequestID := strings.TrimSpace(req.ClientRequestID)
	if clientRequestID == "" {
		clientRequestID = uuid.NewString()
	}
	if len(clientRequestID) > 128 {
		return nil, fmt.Errorf("client_request_id 过长")
	}
	now := time.Now().UTC()

	doctorName, departmentCode, err := s.store.DoctorContext(ctx, tenantID, actorID)
	if err != nil {
		return nil, err
	}

	// 患者：与实时 Start 一致，选中的 customer 或匿名占位客户。
	var patient *patientInfo
	if req.CustomerID != nil && *req.CustomerID > 0 {
		patient, err = s.store.GetPatient(ctx, tenantID, *req.CustomerID)
		if err != nil {
			return nil, err
		}
	} else {
		patient, err = s.store.EnsureAnonymousCustomer(ctx, tenantID, actorID, now)
		if err != nil {
			return nil, err
		}
		req.CustomerID = &patient.ID
	}

	// 模板：与实时 Start 一致，按医生科室解析。
	var templateVersionID string
	if strings.TrimSpace(req.TemplateVersionID) != "" {
		templateVersionID, documentType, err = s.store.GetPublishedTemplateVersion(ctx, tenantID, req.TemplateVersionID, documentType, visitType)
		if err != nil {
			return nil, err
		}
	} else {
		resolved, resolveErr := emrtemplate.ResolveCurrentTemplate(ctx, s.store.pool, tenantID, departmentCode, documentType, visitType)
		if resolveErr != nil {
			return nil, resolveErr
		}
		templateVersionID = resolved.ID
		documentType = resolved.DocumentType
	}

	// 1) OSS 上传（失败不创建就诊/草稿）。
	objectKey := fmt.Sprintf("recordings/%d/upload/%s/%s%s", tenantID, now.In(cstZone()).Format("2006/01/02"), uuid.NewString(), req.Extension)
	fileURL, err := s.ossClient.UploadBytes(ctx, objectKey, req.Payload, &ossutil.UploadOptions{ContentType: req.MIMEType})
	if err != nil {
		return nil, fmt.Errorf("上传录音失败: %w", err)
	}

	// 2) 录音入库并入队：归属当前医生；自动补建 encounter（source_type=recording），并回填患者。
	ingestResp, created, err := s.recordings.IngestOwnedAudioAndEnqueue(ctx, recording.OwnedAudioIngestRequest{
		TenantID:        tenantID,
		EmployeeID:      actorID,
		CustomerID:      &patient.ID,
		PatientID:       patient.PatientID,
		FileURL:         fileURL,
		FileName:        req.FileName,
		MIMEType:        req.MIMEType,
		DurationSeconds: req.DurationSeconds,
		// recordings.recorded_at 是 timestamp without time zone，库里约定存北京时间挂钟；
		// 直接传 UTC 会让病历/接诊时间早 8 小时。
		RecordedAt:    func() *time.Time { t := now.In(cstZone()); return &t }(),
		OSSKey:        objectKey,
		Source:        "upload",
		BusinessScope: "doctor",
		Scene:         "consultation",
		TriggerSource: "emr_upload",
	})
	if err != nil {
		if !created {
			if deleteErr := s.ossClient.DeleteFile(ctx, objectKey); deleteErr != nil {
				slog.Error("emr upload rollback object failed", "tenant_id", tenantID, "object_key", objectKey, "error", deleteErr)
			}
		}
		recordingID := int64(0)
		encounterID := int64(0)
		if ingestResp != nil {
			recordingID = ingestResp.ID
			if ingestResp.EncounterID != nil {
				encounterID = *ingestResp.EncounterID
			}
		}
		if created || recording.IsWorkerUnavailable(err) {
			return nil, &UploadWorkerUnavailableError{RecordingID: recordingID, EncounterID: encounterID, Err: err}
		}
		return nil, err
	}
	if ingestResp == nil || ingestResp.ID <= 0 {
		return nil, fmt.Errorf("录音入库结果无效")
	}
	var encounterID int64
	if ingestResp.EncounterID != nil && *ingestResp.EncounterID > 0 {
		encounterID = *ingestResp.EncounterID
	} else {
		// IngestOwnedAudioAndEnqueue 在请求未带 encounter 时会补建，但响应对象来自补建前，
		// 这里按录音重新取一次。
		lookupID, lookupErr := s.store.GetEncounterIDByRecordingID(ctx, tenantID, ingestResp.ID)
		if lookupErr != nil {
			return nil, fmt.Errorf("录音已入库但未能关联就诊: %w", lookupErr)
		}
		encounterID = lookupID
	}

	// 3) 创建与实时 Start 同构的病历草稿（空内容）；后续由 worker 分析完成后
	//    经 /internal/emr/records/generate 填充正文并扣量（与实时同一条链路）。
	recordID, lookupErr := s.store.GetRecordByEncounter(ctx, tenantID, encounterID)
	if lookupErr != nil {
		return nil, lookupErr
	}
	if strings.TrimSpace(recordID) == "" {
		standardInput := emrinput.NewRecordingInput(
			clientRequestID,
			tenantID,
			&encounterID,
			nil,
			&emrinput.Patient{
				CustomerID: &patient.ID,
				PatientID:  patient.PatientID,
				Name:       patient.Name,
				Phone:      patient.Phone,
				Gender:     patient.Gender,
				Age:        patient.Age,
			},
			"",
			"",
			nil,
			clientRequestID,
			clientRequestID,
			map[string]any{
				"source_type":             "upload",
				"channel":                 "upload",
				"visit_type":              visitType,
				"doctor_name":             doctorName,
				"medical_department_code": departmentCode,
			},
			now,
		)
		record, createErr := s.records.Create(ctx, tenantID, actorID, emrrecord.CreateRequest{
			EncounterID:       encounterID,
			PatientID:         &patient.ID,
			PatientSnapshot:   patientSnapshot(patient),
			TemplateVersionID: templateVersionID,
			DocumentType:      documentType,
			VisitType:         visitType,
			DepartmentID:      req.DepartmentID,
			DoctorID:          &actorID,
			StartedAt:         &now,
			EncounterContext:  standardInput.EncounterContext(),
			SourceReferences:  standardInput.SourceReferences(),
			StandardInput:     standardInput.StandardInput(),
			Content:           map[string]any{},
		})
		if createErr != nil {
			// 草稿创建失败不阻断：worker 生成时会按 encounter 查找/创建记录。
			slog.Warn("emr upload draft record creation failed", "tenant_id", tenantID, "recording_id", ingestResp.ID, "encounter_id", encounterID, "error", createErr)
			recordID, _ = s.store.GetRecordByEncounter(ctx, tenantID, encounterID)
		} else if record != nil {
			recordID = record.ID
		}
	}

	return &UploadConsultationResponse{
		EncounterID:     encounterID,
		RecordID:        strings.TrimSpace(recordID),
		RecordingID:     ingestResp.ID,
		PatientID:       &patient.ID,
		PatientName:     patientName(patient),
		PatientSnapshot: patientSnapshot(patient),
		AnalysisStatus:  "queued",
	}, nil
}

func cstZone() *time.Location {
	return time.FixedZone("CST", 8*3600)
}
