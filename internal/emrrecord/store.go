package emrrecord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrdiagnosis"
	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrquality"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const recordColumns = `
	r.id, r.tenant_id, r.encounter_id, r.customer_id, r.patient_snapshot_json,
	r.template_id, r.document_type, r.visit_type, r.department_id, r.doctor_id,
	(SELECT t.code FROM emr_templates t WHERE t.id=r.template_id), NULL::varchar, r.started_at, r.ended_at, r.encounter_context_json, r.source_references_json,
	r.content_json, ''::varchar,
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	r.status, r.revision_no,
	r.confirmed_by, r.confirmed_at,
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	r.submitted_at, r.archived_at, r.voided_at, r.created_by, r.created_at,
	COALESCE(r.updated_at, r.created_at), r.updated_at,
	COALESCE(r.current_score_status, '未评分'), r.current_total_score, COALESCE(r.current_grade, ''), COALESCE(r.current_score_version, ''), r.current_quality_run_id,
	COALESCE(r.quality_status, ''), COALESCE(r.quality_status_reason, ''), r.quality_status_at,
	COALESCE(r.generation_status, ''), COALESCE(r.generation_issues_json, '[]'::jsonb), COALESCE(r.generation_failure_reason, ''), r.generation_status_at,
	COALESCE((SELECT rec.duration FROM recordings rec WHERE rec.id = NULLIF(r.source_references_json->>'recording_id','')::bigint), 0)::int`

// recordListColumns 供「列表」使用：只回列表界面上真正会渲染的字段。
// content_json 原本是整份病历（生产上单条几 KB），列表只用得到其中十几个字段；
// 完整内容由 GET /emr/records/{id} 负责。source_references_json 同理，列表不使用。
const recordListColumns = `
	r.id, r.tenant_id, r.encounter_id, r.customer_id, r.patient_snapshot_json,
	r.template_id, r.document_type, r.visit_type, r.department_id, r.doctor_id,
	(SELECT t.code FROM emr_templates t WHERE t.id=r.template_id), NULL::varchar, r.started_at, r.ended_at, r.encounter_context_json, '{}'::jsonb,
	CASE WHEN r.content_json IS NULL THEN NULL ELSE jsonb_strip_nulls(jsonb_build_object(
		'chief_complaint', to_jsonb(r.content_json)->'chief_complaint',
		'present_illness', to_jsonb(r.content_json)->'present_illness',
		'history', to_jsonb(r.content_json)->'history',
		'past_history', to_jsonb(r.content_json)->'past_history',
		'allergy_history', to_jsonb(r.content_json)->'allergy_history',
		'physical_exam', to_jsonb(r.content_json)->'physical_exam',
		'examination', to_jsonb(r.content_json)->'examination',
		'auxiliary_exam', to_jsonb(r.content_json)->'auxiliary_exam',
		'tests', to_jsonb(r.content_json)->'tests',
		'diagnosis', to_jsonb(r.content_json)->'diagnosis',
		'prescription', to_jsonb(r.content_json)->'prescription',
		'treatment', to_jsonb(r.content_json)->'treatment',
		'disposition', to_jsonb(r.content_json)->'disposition',
		'medical_advice', to_jsonb(r.content_json)->'medical_advice',
		'personal_history', to_jsonb(r.content_json)->'personal_history',
		'family_history', to_jsonb(r.content_json)->'family_history',
		'followup', to_jsonb(r.content_json)->'followup',
		'supplement', to_jsonb(r.content_json)->'supplement',
		'tcm_diagnosis', to_jsonb(r.content_json)->'tcm_diagnosis',
		'tcm_four_examinations', to_jsonb(r.content_json)->'tcm_four_examinations'
	)) END, ''::varchar,
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	r.status, r.revision_no,
	r.confirmed_by, r.confirmed_at,
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	(SELECT s.id FROM emr_record_snapshots s WHERE s.record_id=r.id ORDER BY s.snapshot_no DESC LIMIT 1),
	r.submitted_at, r.archived_at, r.voided_at, r.created_by, r.created_at,
	COALESCE(r.updated_at, r.created_at), r.updated_at,
	COALESCE(r.current_score_status, '未评分'), r.current_total_score, COALESCE(r.current_grade, ''), COALESCE(r.current_score_version, ''), r.current_quality_run_id,
	COALESCE(r.quality_status, ''), COALESCE(r.quality_status_reason, ''), r.quality_status_at,
	COALESCE(r.generation_status, ''), COALESCE(r.generation_issues_json, '[]'::jsonb), COALESCE(r.generation_failure_reason, ''), r.generation_status_at,
	COALESCE((SELECT rec.duration FROM recordings rec WHERE rec.id = NULLIF(r.source_references_json->>'recording_id','')::bigint), 0)::int`

func scanRecord(row pgx.Row) (*Record, error) {
	item := &Record{}
	var patient, encounterContext, sourceReferences, content, generationIssues []byte
	err := row.Scan(
		&item.ID, &item.TenantID, &item.EncounterID, &item.PatientID, &patient,
		&item.TemplateVersionID, &item.DocumentType, &item.VisitType, &item.DepartmentID, &item.DoctorID,
		&item.TemplateCode, &item.SpecialtyModule, &item.StartedAt, &item.EndedAt, &encounterContext, &sourceReferences,
		&content, &item.WorkingDigest, &item.CurrentSnapshotID, &item.Status, &item.RevisionNo,
		&item.ConfirmedBy, &item.ConfirmedAt, &item.ConfirmedSnapshotID, &item.ArchivedSnapshotID,
		&item.SubmittedAt, &item.ArchivedAt, &item.VoidedAt, &item.CreatedBy, &item.CreatedAt,
		&item.LastSavedAt, &item.UpdatedAt, &item.CurrentScoreStatus, &item.CurrentTotalScore, &item.CurrentGrade, &item.CurrentScoreVersion, &item.CurrentQualityRunID,
		&item.QualityStatus, &item.QualityStatusReason, &item.QualityStatusAt,
		&item.GenerationStatus, &generationIssues, &item.GenerationFailureReason, &item.GenerationStatusAt,
		&item.RecordingDurationSeconds,
	)
	if err != nil {
		return nil, err
	}
	item.PatientSnapshot = decodeObject(patient)
	item.EncounterContext = decodeObject(encounterContext)
	item.SourceReferences = decodeObject(sourceReferences)
	item.WorkingContent = decodeObject(content)
	item.WorkingDigest = digest(item.WorkingContent)
	item.GenerationIssues = decodeGenerationIssues(generationIssues)
	item.GenerationFailureReason = normalizeLegacyGenerationIssueCopy(item.GenerationFailureReason)
	return item, nil
}

// GetRaw 返回未做客户资料回填的病历记录。归档/确认的 digest 一致性校验必须
// 使用这里的原始持久化字段；Get 会把 customers 表的 name/phone/extra_data 合并进
// PatientSnapshot，导致与落库 content_digest 永远对不上。
func (s *Store) GetRaw(ctx context.Context, tenantID int64, id string) (*Record, error) {
	item, err := scanRecord(s.pool.QueryRow(ctx, "SELECT "+recordColumns+" FROM emr_records r WHERE r.id=$1 AND r.tenant_id=$2", id, tenantID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get emr record: %w", err)
	}
	return item, nil
}

// FindIDByEncounter 返回同一接诊已存在的病历 id（只读）。
//
// 正式草稿生成按 encounter_id 复用同一条病历：重复触发会更新同一条记录，
// 草稿扣量幂等键也随之复用。调用方据此判断"这笔草稿是否已经扣过"。
// 没有记录时返回空串与 nil error。
func (s *Store) FindIDByEncounter(ctx context.Context, tenantID, encounterID int64) (string, error) {
	if s == nil || s.pool == nil || tenantID <= 0 || encounterID <= 0 {
		return "", nil
	}
	var id string
	err := s.pool.QueryRow(ctx, `
		SELECT id
		FROM emr_records
		WHERE tenant_id=$1 AND encounter_id=$2
		ORDER BY created_at DESC NULLS LAST, id DESC
		LIMIT 1
	`, tenantID, encounterID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find emr record by encounter: %w", err)
	}
	return id, nil
}

func (s *Store) Get(ctx context.Context, tenantID int64, id string) (*Record, error) {
	item, err := s.GetRaw(ctx, tenantID, id)
	if err != nil || item == nil {
		return item, err
	}
	if item.DoctorID > 0 {
		var doctorName, departmentCode string
		err := s.pool.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(NULLIF(e.full_name, ''), 'unknown'), NULLIF(e.name, ''), NULLIF(e.username, ''), ''),
			       COALESCE(NULLIF(e.medical_department_code, ''), '')
			FROM employees e WHERE e.id=$1 AND e.tenant_id=$2 AND e.deleted_at IS NULL
		`, item.DoctorID, tenantID).Scan(&doctorName, &departmentCode)
		if err == nil {
			if strings.TrimSpace(doctorName) != "" {
				item.EncounterContext["doctor_name"] = doctorName
			}
			if strings.TrimSpace(departmentCode) != "" {
				item.EncounterContext["medical_department_code"] = departmentCode
			}
		}
	}
	customerID := int64(0)
	if item.PatientID != nil {
		customerID = *item.PatientID
	}
	if customerID == 0 {
		switch value := item.PatientSnapshot["customer_id"].(type) {
		case float64:
			customerID = int64(value)
		case int:
			customerID = int64(value)
		case int64:
			customerID = value
		}
	}
	if customerID > 0 {
		var name, phone, gender string
		var age *int
		var birthDate *time.Time
		var extra []byte
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(phone,''), COALESCE(gender,''), age, birth_date, COALESCE(extra_data,'{}'::jsonb) FROM customers WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL`, customerID, tenantID).Scan(&name, &phone, &gender, &age, &birthDate, &extra); err == nil {
			for key, value := range decodeObject(extra) {
				if _, exists := item.PatientSnapshot[key]; !exists {
					item.PatientSnapshot[key] = value
				}
			}
			if item.PatientSnapshot["name"] == nil || strings.TrimSpace(fmt.Sprint(item.PatientSnapshot["name"])) == "" {
				item.PatientSnapshot["name"] = name
			}
			if item.PatientSnapshot["phone"] == nil || strings.TrimSpace(fmt.Sprint(item.PatientSnapshot["phone"])) == "" {
				item.PatientSnapshot["phone"] = phone
			}
			if item.PatientSnapshot["gender"] == nil || strings.TrimSpace(fmt.Sprint(item.PatientSnapshot["gender"])) == "" {
				item.PatientSnapshot["gender"] = gender
			}
			if item.PatientSnapshot["age"] == nil && age != nil {
				item.PatientSnapshot["age"] = *age
			}
			// 老病历快照没有出生日期：从患者主档回填（患者补录后无需重建病历即可完成接诊）。
			if item.PatientSnapshot["birth_date"] == nil || strings.TrimSpace(fmt.Sprint(item.PatientSnapshot["birth_date"])) == "" {
				if birthDate != nil && !birthDate.IsZero() {
					item.PatientSnapshot["birth_date"] = birthDate.Format("2006-01-02")
				}
			}
		}
	}
	return item, nil
}

func (s *Store) List(ctx context.Context, tenantID int64, status string) ([]*Record, error) {
	args := []any{tenantID}
	where := "r.tenant_id=$1"
	if status != "" {
		where += " AND r.status=$2"
		args = append(args, status)
	}
	return s.list(ctx, "SELECT "+recordListColumns+" FROM emr_records r WHERE "+where+" ORDER BY r.updated_at DESC", args...)
}

func (s *Store) ListScoped(ctx context.Context, tenantID int64, status string, access *emrpermission.Access) ([]*Record, error) {
	args := []any{tenantID}
	where := "r.tenant_id=$1"
	if status != "" {
		args = append(args, status)
		where += fmt.Sprintf(" AND r.status=$%d", len(args))
	}
	if access != nil && !access.Admin && access.Scope != "tenant" {
		switch access.Scope {
		case "self":
			args = append(args, access.UserID)
			where += fmt.Sprintf(" AND r.doctor_id=$%d", len(args))
		case "department":
			if len(access.DepartmentIDs) == 0 {
				return []*Record{}, nil
			}
			args = append(args, access.DepartmentIDs)
			where += fmt.Sprintf(" AND r.department_id = ANY($%d)", len(args))
		default:
			return []*Record{}, nil
		}
	}
	return s.list(ctx, "SELECT "+recordListColumns+" FROM emr_records r WHERE "+where+" ORDER BY r.updated_at DESC", args...)
}

// ListFilter 病历列表过滤条件。
type ListFilter struct {
	Status         string // 精确状态
	Queue          string // pending / archived / returned（审核归档队列）
	Keyword        string
	DoctorID       int64
	DepartmentCode string // 医疗科室 code（encounter_context_json.medical_department_code）
	ScoreStatus    string // 质控评分状态（current_score_status）
}

// ListScopedPaginated 分页列出授权范围内的病历，支持多种过滤。
func (s *Store) ListScopedPaginated(ctx context.Context, tenantID int64, filter ListFilter, page, pageSize int, access *emrpermission.Access) ([]*Record, int, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	args := []any{tenantID}
	where := "r.tenant_id=$1"
	if filter.Status != "" {
		args = append(args, filter.Status)
		where += fmt.Sprintf(" AND r.status=$%d", len(args))
	}
	switch filter.Queue {
	case "archived":
		args = append(args, "已归档")
		where += fmt.Sprintf(" AND r.status=$%d", len(args))
	case "returned":
		args = append(args, "退回")
		where += fmt.Sprintf(" AND r.status=$%d", len(args))
	case "pending":
		where += " AND r.status NOT IN ('草稿','需补全','已归档','退回')"
	}
	if filter.DoctorID > 0 {
		args = append(args, filter.DoctorID)
		where += fmt.Sprintf(" AND r.doctor_id=$%d", len(args))
	}
	if filter.DepartmentCode != "" {
		args = append(args, filter.DepartmentCode)
		where += fmt.Sprintf(" AND r.encounter_context_json->>'medical_department_code'=$%d", len(args))
	}
	if filter.ScoreStatus != "" {
		args = append(args, filter.ScoreStatus)
		where += fmt.Sprintf(" AND COALESCE(r.current_score_status,'未评分')=$%d", len(args))
	}
	if filter.Keyword != "" {
		args = append(args, "%"+filter.Keyword+"%")
		n := len(args)
		where += fmt.Sprintf(` AND (
			CAST(r.id AS TEXT) ILIKE $%d
			OR r.document_type ILIKE $%d
			OR r.visit_type ILIKE $%d
			OR r.patient_snapshot_json::text ILIKE $%d
			OR EXISTS (SELECT 1 FROM employees e WHERE e.id=r.doctor_id AND e.tenant_id=r.tenant_id AND (e.full_name ILIKE $%d OR e.name ILIKE $%d OR e.username ILIKE $%d))
		)`, n, n, n, n, n, n, n)
	}
	if access != nil && !access.Admin && access.Scope != "tenant" {
		switch access.Scope {
		case "self":
			args = append(args, access.UserID)
			where += fmt.Sprintf(" AND r.doctor_id=$%d", len(args))
		case "department":
			if len(access.DepartmentIDs) == 0 {
				return []*Record{}, 0, nil
			}
			args = append(args, access.DepartmentIDs)
			where += fmt.Sprintf(" AND r.department_id = ANY($%d)", len(args))
		default:
			return []*Record{}, 0, nil
		}
	}
	var total int
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM emr_records r WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count emr records: %w", err)
	}
	args = append(args, pageSize, (page-1)*pageSize)
	query := "SELECT " + recordListColumns + " FROM emr_records r WHERE " + where + " ORDER BY r.updated_at DESC LIMIT $" + strconv.Itoa(len(args)-1) + " OFFSET $" + strconv.Itoa(len(args))
	items, err := s.list(ctx, query, args...)
	return items, total, err
}

// CountByState 返回授权范围内各队列的病历数（pending/archived/returned）以及
// 当前审核人还没看过的待审数（unread，菜单角标用）。
func (s *Store) CountByState(ctx context.Context, tenantID int64, access *emrpermission.Access, employeeID int64) (pending, archived, returned, unread int, err error) {
	args := []any{tenantID}
	where := "r.tenant_id=$1"
	if access != nil && !access.Admin && access.Scope != "tenant" {
		switch access.Scope {
		case "self":
			args = append(args, access.UserID)
			where += fmt.Sprintf(" AND r.doctor_id=$%d", len(args))
		case "department":
			if len(access.DepartmentIDs) == 0 {
				return 0, 0, 0, 0, nil
			}
			args = append(args, access.DepartmentIDs)
			where += fmt.Sprintf(" AND r.department_id = ANY($%d)", len(args))
		default:
			return 0, 0, 0, 0, nil
		}
	}
	err = s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE r.status NOT IN ('草稿','需补全','已归档','退回')),
			COUNT(*) FILTER (WHERE r.status = '已归档'),
			COUNT(*) FILTER (WHERE r.status = '退回')
		FROM emr_records r WHERE `+where, args...).Scan(&pending, &archived, &returned)
	if err != nil {
		return pending, archived, returned, 0, err
	}
	if employeeID > 0 {
		unreadArgs := append(append([]any{}, args...), employeeID)
		unreadWhere := fmt.Sprintf("%s AND r.status NOT IN ('草稿','需补全','已归档','退回') AND NOT EXISTS (SELECT 1 FROM user_resource_reads m WHERE m.tenant_id=$1 AND m.employee_id=$%d AND m.resource_type='emr_record' AND m.resource_id=r.id::text)", where, len(unreadArgs))
		if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM emr_records r WHERE `+unreadWhere, unreadArgs...).Scan(&unread); err != nil {
			return pending, archived, returned, 0, err
		}
	}
	return pending, archived, returned, unread, nil
}

func (s *Store) list(ctx context.Context, query string, args ...any) ([]*Record, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list emr records: %w", err)
	}
	defer rows.Close()
	items := make([]*Record, 0)
	for rows.Next() {
		item, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 列表查询使用批量补齐，避免每行单独查一次员工；详情接口已有同等补齐逻辑。
	if len(items) == 0 || len(args) == 0 {
		return items, nil
	}
	doctorIDs := make([]int64, 0, len(items))
	seen := make(map[int64]struct{}, len(items))
	for _, item := range items {
		if item.DoctorID > 0 {
			if _, ok := seen[item.DoctorID]; !ok {
				doctorIDs = append(doctorIDs, item.DoctorID)
				seen[item.DoctorID] = struct{}{}
			}
		}
	}
	if len(doctorIDs) == 0 {
		return items, nil
	}
	doctors, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(NULLIF(NULLIF(full_name, ''), 'unknown'), NULLIF(name, ''), NULLIF(username, ''), '')
		FROM employees
		WHERE tenant_id=$1 AND id = ANY($2::bigint[]) AND deleted_at IS NULL
	`, args[0], doctorIDs)
	if err != nil {
		return nil, fmt.Errorf("list emr records: load doctor names: %w", err)
	}
	names := make(map[int64]string, len(doctorIDs))
	for doctors.Next() {
		var id int64
		var name string
		if err := doctors.Scan(&id, &name); err != nil {
			doctors.Close()
			return nil, err
		}
		names[id] = strings.TrimSpace(name)
	}
	if err := doctors.Err(); err != nil {
		doctors.Close()
		return nil, err
	}
	doctors.Close()
	for _, item := range items {
		if name := names[item.DoctorID]; name != "" {
			if item.EncounterContext == nil {
				item.EncounterContext = map[string]any{}
			}
			item.EncounterContext["doctor_name"] = name
		}
	}
	return items, nil
}

func (s *Store) ListByPatient(ctx context.Context, tenantID, patientID int64, page, pageSize int) ([]*Record, int, error) {
	return s.listByPatient(ctx, tenantID, patientID, page, pageSize, nil)
}

func (s *Store) ListByPatientScoped(ctx context.Context, tenantID, patientID int64, page, pageSize int, access *emrpermission.Access) ([]*Record, int, error) {
	return s.listByPatient(ctx, tenantID, patientID, page, pageSize, access)
}

func (s *Store) listByPatient(ctx context.Context, tenantID, patientID int64, page, pageSize int, access *emrpermission.Access) ([]*Record, int, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	args := []any{tenantID, patientID}
	where := "r.tenant_id=$1 AND r.customer_id=$2"
	if access != nil && !access.Admin && access.Scope != "tenant" {
		switch access.Scope {
		case "self":
			args = append(args, access.UserID)
			where += fmt.Sprintf(" AND r.doctor_id=$%d", len(args))
		case "department":
			if len(access.DepartmentIDs) == 0 {
				return []*Record{}, 0, nil
			}
			args = append(args, access.DepartmentIDs)
			where += fmt.Sprintf(" AND r.department_id = ANY($%d)", len(args))
		default:
			return []*Record{}, 0, nil
		}
	}
	var total int
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM emr_records r WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count emr records by patient: %w", err)
	}
	args = append(args, pageSize, (page-1)*pageSize)
	query := "SELECT " + recordListColumns + " FROM emr_records r WHERE " + where + " ORDER BY r.started_at DESC, r.updated_at DESC LIMIT $" + strconv.Itoa(len(args)-1) + " OFFSET $" + strconv.Itoa(len(args))
	items, err := s.list(ctx, query, args...)
	return items, total, err
}

func (s *Store) Create(ctx context.Context, tenantID, actorID int64, req CreateRequest) (*Record, error) {
	var templateCode string
	if err := s.pool.QueryRow(ctx, `SELECT code FROM emr_templates WHERE id=$1 AND tenant_id IN (0,$2)`, req.TemplateVersionID, tenantID).Scan(&templateCode); err != nil {
		return nil, fmt.Errorf("load emr template: %w", err)
	}
	if err := emrdiagnosis.Validate(templateCode, req.Content, false); err != nil {
		return nil, err
	}
	patient := encodeObject(req.PatientSnapshot)
	encounterContext := encodeObject(req.EncounterContext)
	sourceReferences := encodeObject(req.SourceReferences)
	if len(req.StandardInput) > 0 {
		encounterContext = mergeObjectJSON(encounterContext, map[string]any{"standard_input": req.StandardInput})
		sourceReferences = mergeObjectJSON(sourceReferences, map[string]any{"standard_input": req.StandardInput})
	}
	content := encodeObject(req.Content)
	startedAt := time.Now().UTC()
	if req.StartedAt != nil {
		startedAt = req.StartedAt.UTC()
	}
	doctorID := actorID
	if req.DoctorID != nil && *req.DoctorID > 0 {
		doctorID = *req.DoctorID
	}
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO emr_records
		(tenant_id, encounter_id, customer_id, patient_snapshot_json, template_id,
		 document_type, visit_type, department_id, doctor_id,
		 started_at, ended_at, encounter_context_json, source_references_json, content_json,
		 status, created_by)
		SELECT $1,$2,$3,$4::jsonb,t.id,COALESCE(NULLIF($15,''),t.document_type),$14,$5,$6,
		       $7,$8,$9::jsonb,$10::jsonb,$11::jsonb,'草稿',$12
		FROM emr_templates t
		JOIN encounters e ON e.id=$2 AND e.tenant_id=$1
		WHERE t.id=$13 AND t.status='published' AND t.is_current=true
		  AND t.visit_type IN ($14,'通用')
		  AND ($15='' OR t.document_type=$15)
		  AND (t.department_id IS NULL OR t.department_id=$5)
		  AND t.tenant_id IN (0,$1)
		RETURNING id
	`, tenantID, req.EncounterID, req.PatientID, patient, req.DepartmentID, doctorID,
		startedAt, req.EndedAt, encounterContext, sourceReferences, content, actorID, req.TemplateVersionID, req.VisitType, req.DocumentType).Scan(&id)
	if err != nil {
		if isEncounterAlreadyUsed(err) {
			return nil, fmt.Errorf("该接诊已经创建门急诊病历，不能重复创建")
		}
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("共享接诊或已发布病历模板不存在")
		}
		return nil, fmt.Errorf("create emr record: %w", err)
	}
	return s.Get(ctx, tenantID, id)
}

func isEncounterAlreadyUsed(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "emr_records_tenant_encounter_uq"
}

func isPlaceholderPatientName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return trimmed == "" || (strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && strings.Contains(trimmed, "接待的客户"))
}

func patientString(snapshot map[string]any, key string) string {
	value, _ := snapshot[key].(string)
	return strings.TrimSpace(value)
}

// syncCustomerFromPatientSnapshot 把医生在病历里填写的真实姓名同步回客户主档。
// 不覆盖匿名占位名；客户主档是客户总监/接待记录/客户搜索的统一来源。
func syncCustomerFromPatientSnapshot(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, tenantID int64, recordID string, snapshot map[string]any) error {
	name := patientString(snapshot, "name")
	if isPlaceholderPatientName(name) {
		return nil
	}
	var customerID, encounterID int64
	if err := q.QueryRow(ctx, `
		SELECT COALESCE(customer_id,0), COALESCE(encounter_id,0)
		FROM emr_records WHERE tenant_id=$1 AND id=$2
	`, tenantID, recordID).Scan(&customerID, &encounterID); err != nil {
		return err
	}
	if customerID > 0 {
		if _, err := q.Exec(ctx, `
			UPDATE customers SET
				name=$1,
				phone=COALESCE(NULLIF($2,''), phone),
				gender=COALESCE(NULLIF($3,''), gender),
				age=COALESCE(NULLIF($4,0), age),
				pinyin='',
				initials='',
				updated_at=NOW()
			WHERE tenant_id=$5 AND id=$6 AND deleted_at IS NULL
		`, name, patientString(snapshot, "phone"), patientString(snapshot, "gender"), snapshot["age"], tenantID, customerID); err != nil {
			return err
		}
	}
	if encounterID > 0 {
		if _, err := q.Exec(ctx, `
			UPDATE encounters SET patient_name=$1, updated_at=NOW()
			WHERE tenant_id=$2 AND id=$3
		`, name, tenantID, encounterID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SaveWorking(ctx context.Context, tenantID, actorID int64, id string, content, patientSnapshot map[string]any) (*Record, error) {
	var templateCode string
	if err := s.pool.QueryRow(ctx, `SELECT t.code FROM emr_records r JOIN emr_templates t ON t.id=r.template_id WHERE r.id=$1 AND r.tenant_id=$2`, id, tenantID).Scan(&templateCode); err != nil {
		return nil, fmt.Errorf("load emr template: %w", err)
	}
	if err := emrdiagnosis.Validate(templateCode, content, false); err != nil {
		return nil, err
	}
	raw := encodeObject(content)
	var cmd pgconn.CommandTag
	var err error
	if patientSnapshot == nil {
		cmd, err = s.pool.Exec(ctx, `
			UPDATE emr_records
			SET content_json=$3::jsonb, updated_at=NOW()
			WHERE id=$1 AND tenant_id=$2 AND status IN ('草稿','需补全','退回')
		`, id, tenantID, raw)
	} else {
		cmd, err = s.pool.Exec(ctx, `
			UPDATE emr_records
			SET content_json=$3::jsonb, patient_snapshot_json=$4::jsonb, updated_at=NOW()
			WHERE id=$1 AND tenant_id=$2 AND status IN ('草稿','需补全','退回')
		`, id, tenantID, raw, encodeObject(patientSnapshot))
	}
	if err != nil {
		return nil, fmt.Errorf("save emr working content: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return nil, fmt.Errorf("record not found or not editable")
	}
	if patientSnapshot != nil {
		if err := syncCustomerFromPatientSnapshot(ctx, s.pool, tenantID, id, patientSnapshot); err != nil {
			return nil, fmt.Errorf("sync customer from emr snapshot: %w", err)
		}
	}
	_ = actorID
	return s.Get(ctx, tenantID, id)
}

// SaveGeneratedWorkingDraft 将一次完整录音生成的结构化结果写入病历工作稿。
//
// Worker 可能因为重试而重复发送同一接诊，因此这里不能简单执行 INSERT：
// emr_records 对 tenant_id + encounter_id 有唯一约束。方法在同一事务中
// 先锁定已有记录；没有记录时创建，有可编辑记录时更新，已经进入正式流程
// 的记录则拒绝 AI 结果覆盖。这样可以保证并发重试不会产生第二份病历，也
// 不会破坏医生已经提交、确认或归档的内容。
//
// 当前开发库的正式病历表仍使用 customer_id、patient_snapshot_json、
// template_id 和 content_json 这些列名，本方法严格按照当前表结构写入，
// 不引入另一套字段，也不通过旧的 Create + SaveWorking 链路绕过状态校验。
//
// 署名：Codex
// 时间：2026-09-13
func (s *Store) SaveGeneratedWorkingDraft(ctx context.Context, tenantID int64, req GeneratedWorkingDraftRequest) (*GeneratedWorkingDraftOutcome, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	if req.EncounterID <= 0 {
		return nil, fmt.Errorf("encounter_id is required")
	}
	if strings.TrimSpace(req.TemplateID) == "" {
		return nil, fmt.Errorf("template_id is required")
	}
	if req.DoctorID <= 0 {
		return nil, fmt.Errorf("doctor_id is required")
	}
	documentType := strings.TrimSpace(req.DocumentType)
	if documentType == "" {
		documentType = "门诊病历"
	}
	if documentType != "门诊病历" && documentType != "急诊病历" {
		return nil, fmt.Errorf("invalid document_type")
	}
	visitType := strings.TrimSpace(req.VisitType)
	if visitType == "" || visitType == "通用" {
		visitType = "初诊"
	}
	if visitType != "初诊" && visitType != "复诊" {
		return nil, fmt.Errorf("invalid visit_type")
	}
	startedAt := req.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}

	patient := encodeObject(req.PatientSnapshot)
	encounterContext := encodeObject(req.EncounterContext)
	sourceReferences := encodeObject(req.SourceReferences)
	content := encodeObject(req.Content)
	generationStatus := strings.TrimSpace(req.GenerationStatus)
	issuesRaw, err := json.Marshal(req.GenerationIssues)
	if err != nil {
		return nil, fmt.Errorf("marshal generation issues: %w", err)
	}
	if req.GenerationIssues == nil {
		issuesRaw = []byte("[]")
	}
	// 生成结果不合格或失败时，流水状态同步标记为「需补全」：与
	// generation_status 一起让列表/详情都能看到；二者仍分开维护。
	insertStatus := "草稿"
	if generationStatus == GenerationStatusIncomplete || generationStatus == GenerationStatusFailed {
		insertStatus = "需补全"
	}

	var templateCode string
	if err := s.pool.QueryRow(ctx, `SELECT code FROM emr_templates WHERE id=$1 AND tenant_id IN (0,$2)`, req.TemplateID, tenantID).Scan(&templateCode); err != nil {
		return nil, fmt.Errorf("load generated emr template: %w", err)
	}
	if err := emrdiagnosis.Validate(templateCode, req.Content, false); err != nil {
		return nil, err
	}
	templateSections, err := s.listTemplateSections(ctx, req.TemplateID)
	if err != nil {
		return nil, fmt.Errorf("load generated emr template sections: %w", err)
	}
	placeholderContent := placeholderGenerationContent(&emrtemplate.PublishedVersionDetail{Sections: templateSections})

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin generated emr save: %w", err)
	}
	defer tx.Rollback(ctx)

	var recordID string
	var beforeStatus string
	var existingContentRaw []byte
	err = tx.QueryRow(ctx, `
		SELECT id, status, content_json
		FROM emr_records
		WHERE tenant_id=$1 AND encounter_id=$2
		FOR UPDATE
	`, tenantID, req.EncounterID).Scan(&recordID, &beforeStatus, &existingContentRaw)
	created := false
	preserveContent := false
	if err == pgx.ErrNoRows {
		err = tx.QueryRow(ctx, `
			INSERT INTO emr_records
				(tenant_id, encounter_id, customer_id, patient_snapshot_json, template_id,
				 document_type, visit_type, department_id, doctor_id,
				 started_at, ended_at, encounter_context_json, source_references_json,
				 content_json, status, created_by,
				 generation_status, generation_issues_json, generation_failure_reason, generation_status_at)
			VALUES ($1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13::jsonb,$14::jsonb,$15,$16,
				 $17,$18::jsonb,$19,NOW())
			RETURNING id
		`, tenantID, req.EncounterID, req.CustomerID, patient, req.TemplateID,
			documentType, visitType, req.DepartmentID, req.DoctorID, startedAt, req.EndedAt,
			encounterContext, sourceReferences, content, insertStatus, req.CreatedBy,
			generationStatus, string(issuesRaw), req.GenerationFailureReason).Scan(&recordID)
		if err != nil {
			return nil, fmt.Errorf("create generated emr record: %w", err)
		}
		created = true
		beforeStatus = ""
	} else if err != nil {
		return nil, fmt.Errorf("lock generated emr record: %w", err)
	}

	if !created {
		if !editable(beforeStatus) {
			return nil, fmt.Errorf("病历当前状态为%s，不能被录音生成结果覆盖", beforeStatus)
		}
		// 重新生成结果不是「合格」时，如果已有实际病历正文，绝不拿空壳或更少
		// 的内容覆盖医生已有内容；只更新生成状态/问题清单/失败原因，正文与
		// 流转状态保持不变。空草稿和占位草稿不算已有正文，仍按原逻辑写入。
		existingContent := decodeObject(existingContentRaw)
		preserveContent = shouldPreserveExistingWorkingContent(generationStatus, existingContent, placeholderContent)
		if preserveContent {
			if _, err := tx.Exec(ctx, `
				UPDATE emr_records
				SET generation_status=$3,
				    generation_issues_json=$4::jsonb,
				    generation_failure_reason=$5,
				    generation_status_at=NOW(),
				    updated_at=NOW()
				WHERE id=$1 AND tenant_id=$2
			`, recordID, tenantID, generationStatus, string(issuesRaw), req.GenerationFailureReason); err != nil {
				return nil, fmt.Errorf("update generated emr failure metadata: %w", err)
			}
		} else {
			newStatus := beforeStatus
			if beforeStatus == "草稿" || beforeStatus == "需补全" {
				switch generationStatus {
				case GenerationStatusValid:
					newStatus = "草稿"
				case GenerationStatusIncomplete, GenerationStatusFailed:
					newStatus = "需补全"
				}
			}
			if _, err := tx.Exec(ctx, `
				UPDATE emr_records
				SET customer_id=$3,
				    patient_snapshot_json=$4::jsonb,
				    template_id=$5,
				    document_type=$6,
				    visit_type=$7,
				    department_id=$8,
				    doctor_id=$9,
				    started_at=$10,
				    ended_at=$11,
				    encounter_context_json=$12::jsonb,
				    source_references_json=$13::jsonb,
				    content_json=$14::jsonb,
				    status=$15,
				    generation_status=$16,
				    generation_issues_json=$17::jsonb,
				    generation_failure_reason=$18,
				    generation_status_at=NOW(),
				    updated_at=NOW()
				WHERE id=$1 AND tenant_id=$2
			`, recordID, tenantID, req.CustomerID, patient, req.TemplateID,
				documentType, visitType, req.DepartmentID, req.DoctorID, startedAt, req.EndedAt,
				encounterContext, sourceReferences, content, newStatus,
				generationStatus, string(issuesRaw), req.GenerationFailureReason); err != nil {
				return nil, fmt.Errorf("update generated emr record: %w", err)
			}
			if err := syncCustomerFromPatientSnapshot(ctx, tx, tenantID, recordID, req.PatientSnapshot); err != nil {
				return nil, fmt.Errorf("sync customer from generated emr snapshot: %w", err)
			}
		}
	}

	// Keep the generated draft as the first comparison baseline. Automatic
	// saves update emr_records directly; without this snapshot, the first
	// manual save would compare the edited working content with itself and
	// produce an empty audit detail.
	current, err := scanRecord(tx.QueryRow(ctx, "SELECT "+recordColumns+" FROM emr_records r WHERE r.id=$1 AND r.tenant_id=$2", recordID, tenantID))
	if err != nil {
		return nil, fmt.Errorf("load generated emr record for baseline: %w", err)
	}
	if current.CurrentSnapshotID == nil {
		snapshotContent := req.Content
		snapshotPatient := req.PatientSnapshot
		if preserveContent {
			snapshotContent = current.WorkingContent
			snapshotPatient = current.PatientSnapshot
		}
		if _, err := insertSnapshot(ctx, tx, current, req.CreatedBy, snapshotContent, snapshotPatient, encodeObject(snapshotContent), snapshotDigest(current, snapshotContent, snapshotPatient)); err != nil {
			return nil, fmt.Errorf("create generated emr baseline snapshot: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit generated emr save: %w", err)
	}
	record, err := s.Get(ctx, tenantID, recordID)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, fmt.Errorf("generated emr record disappeared after save")
	}
	return &GeneratedWorkingDraftOutcome{
		Record:           record,
		Created:          created,
		BeforeStatus:     beforeStatus,
		AfterStatus:      record.Status,
		ContentPreserved: preserveContent,
	}, nil
}

func (s *Store) SaveFormal(ctx context.Context, tenantID, actorID int64, id string, content, patientSnapshot map[string]any) (*WriteOutcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin formal emr save: %w", err)
	}
	defer tx.Rollback(ctx)
	outcome, err := saveFormalTx(ctx, tx, tenantID, actorID, id, content, patientSnapshot)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit formal emr save: %w", err)
	}
	return outcome, nil
}

func saveFormalTx(ctx context.Context, tx pgx.Tx, tenantID, actorID int64, id string, content, patientSnapshot map[string]any) (*WriteOutcome, error) {
	current, err := scanRecord(tx.QueryRow(ctx, "SELECT "+recordColumns+" FROM emr_records r WHERE r.id=$1 AND r.tenant_id=$2 FOR UPDATE", id, tenantID))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("record not found")
		}
		return nil, fmt.Errorf("lock emr record: %w", err)
	}
	if !editable(current.Status) {
		return nil, fmt.Errorf("record status %s is not editable", current.Status)
	}
	if err := emrdiagnosis.Validate(current.TemplateCode, content, false); err != nil {
		return nil, err
	}
	beforeSnapshot := current.CurrentSnapshotID
	beforeContent := cloneObject(current.WorkingContent)
	beforePatient := cloneObject(current.PatientSnapshot)
	if current.CurrentSnapshotID != nil {
		if previous, snapshotErr := getSnapshotTx(ctx, tx, *current.CurrentSnapshotID); snapshotErr == nil && previous != nil {
			beforeContent = cloneObject(previous.Content)
			beforePatient = cloneObject(previous.PatientSnapshot)
		}
	}
	if patientSnapshot == nil {
		patientSnapshot = current.PatientSnapshot
	}
	contentRaw := encodeObject(content)
	snapshotDigest := snapshotDigest(current, content, patientSnapshot)
	var snapshot *Snapshot
	if current.CurrentSnapshotID == nil || !sameSnapshotDigest(ctx, tx, *current.CurrentSnapshotID, snapshotDigest) {
		snapshot, err = insertSnapshot(ctx, tx, current, actorID, content, patientSnapshot, contentRaw, snapshotDigest)
		if err != nil {
			return nil, err
		}
	} else {
		snapshot, err = getSnapshotTx(ctx, tx, *current.CurrentSnapshotID)
		if err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec(ctx, `
		UPDATE emr_records
		SET content_json=$3::jsonb, patient_snapshot_json=$4::jsonb, updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, id, tenantID, contentRaw, encodeObject(patientSnapshot)); err != nil {
		return nil, fmt.Errorf("update formal emr content: %w", err)
	}
	if err := syncCustomerFromPatientSnapshot(ctx, tx, tenantID, id, patientSnapshot); err != nil {
		return nil, fmt.Errorf("sync customer from emr snapshot: %w", err)
	}
	updated, err := scanRecord(tx.QueryRow(ctx, "SELECT "+recordColumns+" FROM emr_records r WHERE r.id=$1 AND r.tenant_id=$2", id, tenantID))
	if err != nil {
		return nil, err
	}
	return &WriteOutcome{Record: updated, Snapshot: snapshot, BeforeContent: beforeContent, BeforeStatus: current.Status, AfterStatus: current.Status, BeforeSnapshot: beforeSnapshot, BeforePatient: beforePatient}, nil
}

func scoreProjection(report *emrquality.Report) (status string, totalScore, grade any) {
	if report == nil {
		return "未评分", nil, nil
	}
	status = "已完成"
	if report.FailureReason != "" {
		status = "执行失败"
	} else if report.PendingCount > 0 {
		status = "待人工复核"
	} else if !report.ScoreReady {
		status = "未评分"
	}
	if status == "已完成" || status == "待人工复核" {
		totalScore = report.TotalScore
		if strings.TrimSpace(report.Grade) != "" {
			grade = report.Grade
		}
	}
	return status, totalScore, grade
}

// updateScoreProjectionTx 在完成/归档事务内同步病历与快照的当前评分投影，
// 并把最近一次提交/归档级质检标记为已执行。
func updateScoreProjectionTx(ctx context.Context, tx pgx.Tx, tenantID, actorID int64, outcome *WriteOutcome, report *emrquality.Report) error {
	if outcome == nil || outcome.Snapshot == nil || report == nil {
		return fmt.Errorf("score projection requires formal snapshot and report")
	}
	status, totalScore, grade := scoreProjection(report)
	if _, err := tx.Exec(ctx, `
		UPDATE emr_record_snapshots
		SET score_status=$2,total_score=$3,grade=$4,score_version=$5,quality_run_id=$6
		WHERE id=$1
	`, outcome.Snapshot.ID, status, totalScore, grade, report.RuleSetVersion, nullableString(report.RunID)); err != nil {
		return fmt.Errorf("update snapshot score projection: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emr_records
		SET current_score_status=$3,current_total_score=$4,current_grade=$5,current_score_version=$6,current_quality_run_id=$7,
		    quality_status=$8,quality_status_reason='',quality_status_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, outcome.Record.ID, tenantID, status, totalScore, grade, report.RuleSetVersion, nullableString(report.RunID), QualityStatusChecked); err != nil {
		return fmt.Errorf("update record score projection: %w", err)
	}
	return nil
}

// SyncScoreProjection 把已经持久化的质检 run 同步到病历与快照的当前评分投影。
// 供 HIS 保存（纯程序质检）使用：EMR 详情读取的是 emr_records 上的投影字段，
// 只写 emr_record_score_current 会让详情继续显示「未评分」。
// 该方法不修改 quality_status——保存级质检不改变「最近一次提交/归档级质检」语义。
func (s *Store) SyncScoreProjection(ctx context.Context, tenantID int64, outcome *WriteOutcome, report *emrquality.Report) error {
	if outcome == nil || outcome.Snapshot == nil || report == nil {
		return nil
	}
	status, totalScore, grade := scoreProjection(report)
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE emr_record_snapshots
			SET score_status=$2,total_score=$3,grade=$4,score_version=$5,quality_run_id=$6
			WHERE id=$1
		`, outcome.Snapshot.ID, status, totalScore, grade, report.RuleSetVersion, nullableString(report.RunID)); err != nil {
			return fmt.Errorf("update snapshot score projection: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE emr_records
			SET current_score_status=$3,current_total_score=$4,current_grade=$5,current_score_version=$6,current_quality_run_id=$7
			WHERE id=$1 AND tenant_id=$2
		`, outcome.Record.ID, tenantID, status, totalScore, grade, report.RuleSetVersion, nullableString(report.RunID)); err != nil {
			return fmt.Errorf("update record score projection: %w", err)
		}
		return nil
	})
}

// markQualitySkippedTx 在提交事务内记录「本次保存跳过了质检」。
//
// 只在质检被降级（额度不足/服务暂停/到期）时调用：核心操作照常落库，但必须把
// 原因和时间写到业务表上，医生、质控和运营事后都能查到这份病历为什么没质检。
func markQualitySkippedTx(ctx context.Context, tx pgx.Tx, tenantID int64, recordID string, degradation *QualityDegradation) error {
	if degradation == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emr_records
		SET quality_status=$3,quality_status_reason=$4,quality_status_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, recordID, tenantID, degradation.Status, degradation.Message); err != nil {
		return fmt.Errorf("mark emr quality skipped: %w", err)
	}
	return nil
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func insertSnapshot(ctx context.Context, tx pgx.Tx, current *Record, actorID int64, content, patientSnapshot map[string]any, contentRaw, contentDigest string) (*Snapshot, error) {
	patient := encodeObject(patientSnapshot)
	documentContext := encodeObject(snapshotDocumentContext(current))
	var id string
	var snapshotNo int
	err := tx.QueryRow(ctx, `
		INSERT INTO emr_record_snapshots
		(record_id, encounter_id, revision_no, snapshot_no, template_version_id, patient_snapshot,
		 document_context, content, content_digest, formed_by)
		SELECT $1,$2,$3,COALESCE(MAX(snapshot_no),0)+1,$4,$5::jsonb,$6::jsonb,$7::jsonb,$8,$9
		FROM emr_record_snapshots WHERE record_id=$1
		RETURNING id, snapshot_no
	`, current.ID, current.EncounterID, current.RevisionNo, current.TemplateVersionID, patient, documentContext, contentRaw, contentDigest, actorID).Scan(&id, &snapshotNo)
	if err != nil {
		return nil, fmt.Errorf("create emr snapshot: %w", err)
	}
	return &Snapshot{ID: id, RecordID: current.ID, EncounterID: current.EncounterID, RevisionNo: current.RevisionNo, SnapshotNo: snapshotNo, TemplateVersionID: current.TemplateVersionID, PatientSnapshot: patientSnapshot, DocumentContext: decodeObject([]byte(documentContext)), Content: content, ContentDigest: contentDigest, FormedBy: actorID, FormedAt: time.Now().UTC()}, nil
}

func sameSnapshotDigest(ctx context.Context, tx pgx.Tx, id, expected string) bool {
	var actual string
	return tx.QueryRow(ctx, `SELECT content_digest FROM emr_record_snapshots WHERE id=$1`, id).Scan(&actual) == nil && actual == expected
}

const snapshotColumns = `id, record_id, encounter_id, revision_no, snapshot_no, template_version_id,
	patient_snapshot, document_context, content, content_digest, formed_by, formed_at,
	COALESCE(score_status, '未评分'), total_score, COALESCE(grade, ''), COALESCE(score_version, ''), quality_run_id`

const snapshotColumnsWithAlias = `snapshot.id, snapshot.record_id, snapshot.encounter_id, snapshot.revision_no,
	snapshot.snapshot_no, snapshot.template_version_id, snapshot.patient_snapshot, snapshot.document_context,
	snapshot.content, snapshot.content_digest, snapshot.formed_by, snapshot.formed_at,
	COALESCE(snapshot.score_status, '未评分'), snapshot.total_score, COALESCE(snapshot.grade, ''), COALESCE(snapshot.score_version, ''), snapshot.quality_run_id`

func scanSnapshot(row pgx.Row) (*Snapshot, error) {
	item := &Snapshot{}
	var patient, documentContext, content []byte
	err := row.Scan(&item.ID, &item.RecordID, &item.EncounterID, &item.RevisionNo, &item.SnapshotNo,
		&item.TemplateVersionID, &patient, &documentContext, &content, &item.ContentDigest, &item.FormedBy, &item.FormedAt, &item.ScoreStatus, &item.TotalScore, &item.Grade, &item.ScoreVersion, &item.QualityRunID)
	if err != nil {
		return nil, err
	}
	item.PatientSnapshot = decodeObject(patient)
	item.DocumentContext = decodeObject(documentContext)
	item.Content = decodeObject(content)
	return item, nil
}

func getSnapshotTx(ctx context.Context, tx pgx.Tx, id string) (*Snapshot, error) {
	item, err := scanSnapshot(tx.QueryRow(ctx, "SELECT "+snapshotColumns+" FROM emr_record_snapshots WHERE id=$1", id))
	if err != nil {
		return nil, fmt.Errorf("get emr snapshot: %w", err)
	}
	return item, nil
}

func (s *Store) ListSnapshots(ctx context.Context, tenantID int64, recordID string) ([]*Snapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+snapshotColumnsWithAlias+`
		FROM emr_record_snapshots snapshot
		JOIN emr_records r ON r.id=snapshot.record_id
		WHERE r.tenant_id=$1 AND snapshot.record_id=$2
		ORDER BY snapshot.snapshot_no DESC
	`, tenantID, recordID)
	if err != nil {
		return nil, fmt.Errorf("list emr snapshots: %w", err)
	}
	defer rows.Close()
	items := make([]*Snapshot, 0)
	for rows.Next() {
		item, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) GetSnapshot(ctx context.Context, tenantID int64, recordID, snapshotID string) (*Snapshot, error) {
	item, err := scanSnapshot(s.pool.QueryRow(ctx, `
		SELECT `+snapshotColumnsWithAlias+`
		FROM emr_record_snapshots snapshot
		JOIN emr_records r ON r.id=snapshot.record_id
		WHERE r.tenant_id=$1 AND snapshot.record_id=$2 AND snapshot.id=$3
	`, tenantID, recordID, snapshotID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get emr snapshot: %w", err)
	}
	return item, nil
}

func (s *Store) Transition(ctx context.Context, tenantID int64, id, status string, actorID int64, confirmedSnapshot, archivedSnapshot *string, revisionIncrement bool) (*Record, error) {
	cmd, err := s.pool.Exec(ctx, `
		UPDATE emr_records
		SET status=$3::varchar,
		    confirmed_by=CASE WHEN $3::varchar='已完成' THEN $4 WHEN $3::varchar IN ('草稿','需补全','退回') THEN NULL ELSE confirmed_by END,
		    confirmed_at=CASE WHEN $3::varchar='已完成' THEN NOW() WHEN $3::varchar IN ('草稿','需补全','退回') THEN NULL ELSE confirmed_at END,
		    submitted_at=CASE WHEN $3::varchar='已完成' THEN NOW() ELSE submitted_at END,
		    archived_at=CASE WHEN $3::varchar='已归档' THEN NOW() ELSE archived_at END,
		    revision_no=CASE WHEN $5::boolean THEN revision_no + 1 ELSE revision_no END,
		    updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, id, tenantID, status, actorID, revisionIncrement)
	if err != nil {
		return nil, fmt.Errorf("transition emr record: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return nil, fmt.Errorf("record not found")
	}
	return s.Get(ctx, tenantID, id)
}

func (s *Store) WithTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func transitionTx(ctx context.Context, tx pgx.Tx, tenantID int64, id, status string, actorID int64, confirmedSnapshot, archivedSnapshot *string, revisionIncrement bool) (*Record, error) {
	cmd, err := tx.Exec(ctx, `
		UPDATE emr_records
		SET status=$3::varchar,
		    confirmed_by=CASE WHEN $3::varchar='已完成' THEN $4 WHEN $3::varchar IN ('草稿','需补全','退回') THEN NULL ELSE confirmed_by END,
		    confirmed_at=CASE WHEN $3::varchar='已完成' THEN NOW() WHEN $3::varchar IN ('草稿','需补全','退回') THEN NULL ELSE confirmed_at END,
		    submitted_at=CASE WHEN $3::varchar='已完成' THEN NOW() ELSE submitted_at END,
		    archived_at=CASE WHEN $3::varchar='已归档' THEN NOW() ELSE archived_at END,
		    revision_no=CASE WHEN $5::boolean THEN revision_no + 1 ELSE revision_no END,
		    updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, id, tenantID, status, actorID, revisionIncrement)
	if err != nil {
		return nil, fmt.Errorf("transition emr record: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return nil, fmt.Errorf("record not found")
	}
	return scanRecord(tx.QueryRow(ctx, "SELECT "+recordColumns+" FROM emr_records r WHERE r.id=$1 AND r.tenant_id=$2", id, tenantID))
}

func (s *Store) Void(ctx context.Context, tenantID int64, id string) (*Record, error) {
	cmd, err := s.pool.Exec(ctx, `
		UPDATE emr_records
		SET status='已作废', voided_at=NOW(), updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2 AND status NOT IN ('已归档','已作废')
	`, id, tenantID)
	if err != nil {
		return nil, fmt.Errorf("void emr record: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return nil, fmt.Errorf("record not found or cannot be voided")
	}
	return s.Get(ctx, tenantID, id)
}

func (s *Store) GetPublishedTemplateVersion(ctx context.Context, tenantID int64, versionID string) (*emrtemplate.PublishedVersionDetail, error) {
	query := `SELECT t.id,t.id,t.code,t.version_no,t.name,t.document_type,t.visit_type,t.department_id,t.specialty,t.print_title,t.description,t.status,t.created_by,t.published_at,t.published_by,t.disabled_at,t.disabled_by,t.created_at,t.is_current
		FROM emr_templates t
		WHERE t.id=$1 AND t.tenant_id IN (0,$2)`
	var version emrtemplate.TemplateVersion
	if err := s.pool.QueryRow(ctx, query, versionID, tenantID).Scan(&version.ID, &version.TemplateID, &version.TemplateCode, &version.VersionNo, &version.Name, &version.DocumentType, &version.VisitType, &version.DepartmentID, &version.SpecialtyModule, &version.PrintTitle, &version.Description, &version.Status, &version.CreatedBy, &version.PublishedAt, &version.PublishedBy, &version.DisabledAt, &version.DisabledBy, &version.CreatedAt, &version.IsCurrent); err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("load emr published template version: %w", err)
	}
	if version.Status != "published" || !version.IsCurrent {
		return nil, fmt.Errorf("template version is not published")
	}
	sections, err := s.listTemplateSections(ctx, version.ID)
	if err != nil {
		return nil, err
	}
	return &emrtemplate.PublishedVersionDetail{
		Version:  &version,
		Sections: sections,
	}, nil
}

func (s *Store) listTemplateSections(ctx context.Context, versionID string) ([]*emrtemplate.Section, error) {
	rows, err := s.pool.Query(ctx, `SELECT tf.id,tf.template_id,f.code,
		COALESCE(NULLIF(tf.name_override,''), f.name),
		f.content_category,
		COALESCE(NULLIF(tf.input_type_override,''), f.input_type),
		TRUE,tf.is_visible,tf.is_required,tf.display_order,
		COALESCE(NULLIF(tf.description,''), f.description),
		f.options_json,
		COALESCE(NULLIF(tf.structure_json,'{}'::jsonb), f.structure_json)
		FROM emr_template_fields tf JOIN emr_fields f ON f.id=tf.field_id WHERE tf.template_id=$1 ORDER BY tf.display_order`, versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*emrtemplate.Section, 0)
	for rows.Next() {
		item := &emrtemplate.Section{}
		var optionsRaw, structureRaw []byte
		if err := rows.Scan(&item.ID, &item.TemplateVersionID, &item.Code, &item.Name, &item.ContentCategory, &item.InputType, &item.IsCommon, &item.IsVisible, &item.IsRequired, &item.DisplayOrder, &item.Description, &optionsRaw, &structureRaw); err != nil {
			return nil, err
		}
		item.Options = map[string]any{}
		item.Structure = map[string]any{}
		_ = json.Unmarshal(optionsRaw, &item.Options)
		_ = json.Unmarshal(structureRaw, &item.Structure)
		out = append(out, item)
	}
	return out, rows.Err()
}

func editable(status string) bool {
	return status == "草稿" || status == "需补全" || status == "退回"
}

func digest(content map[string]any) string {
	raw, _ := json.Marshal(content)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func snapshotDigest(current *Record, content, patientSnapshot map[string]any) string {
	return digest(map[string]any{
		"patient_snapshot": patientSnapshot,
		"document_context": snapshotDocumentContext(current),
		"content":          content,
	})
}

func cloneObject(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	raw, _ := json.Marshal(value)
	return decodeObject(raw)
}

func snapshotDocumentContext(current *Record) map[string]any {
	return map[string]any{
		"document_type":    current.DocumentType,
		"visit_type":       current.VisitType,
		"department_id":    current.DepartmentID,
		"doctor_id":        current.DoctorID,
		"specialty_module": current.SpecialtyModule,
		"encounter_id":     current.EncounterID,
	}
}

func encodeObject(value map[string]any) string {
	if value == nil {
		return "{}"
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func decodeObject(raw []byte) map[string]any {
	value := map[string]any{}
	_ = json.Unmarshal(raw, &value)
	return value
}

func mergeObjectJSON(base string, patch map[string]any) string {
	current := map[string]any{}
	if strings.TrimSpace(base) != "" {
		_ = json.Unmarshal([]byte(base), &current)
	}
	for k, v := range patch {
		current[k] = v
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return base
	}
	return string(raw)
}

// DoctorDepartmentCode 返回员工当前医疗科室 code（无则空串）。
func (s *Store) DoctorDepartmentCode(ctx context.Context, tenantID, employeeID int64) (string, error) {
	var code string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(medical_department_code, ''), '')
		FROM employees
		WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL
	`, employeeID, tenantID).Scan(&code)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("查询医生科室失败：%w", err)
	}
	return code, nil
}

// SetVisitTypeAndTemplate 更新病历就诊类型与模板（就诊类型变更时重选模板）。
func (s *Store) SetVisitTypeAndTemplate(ctx context.Context, tenantID int64, id, visitType, templateID string) error {
	command, err := s.pool.Exec(ctx, `
		UPDATE emr_records
		SET visit_type=$3, template_id=$4, updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2
	`, id, tenantID, visitType, templateID)
	if err != nil {
		return fmt.Errorf("update record visit type: %w", err)
	}
	if command.RowsAffected() == 0 {
		return fmt.Errorf("病历不存在")
	}
	return nil
}
