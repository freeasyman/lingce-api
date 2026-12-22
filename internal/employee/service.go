package employee

import (
	"context"
	"fmt"
	"strings"

	"github.com/freeasyman/lingce-api/internal/permission"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"golang.org/x/crypto/bcrypt"
)

type Service struct {
	store *Store
}

var medicalDepartmentCodes = map[string]struct{}{
	"general_outpatient": {},
	"internal_medicine":  {},
	"surgery":            {},
	"orthopedics":        {},
	"gynecology":         {},
	"obstetrics":         {},
	"pediatrics":         {},
	"tcm":                {},
	"dental":             {},
	"dermatology":        {},
	"medical_beauty":     {},
	"ophthalmology":      {},
	"otolaryngology":     {},
	"physical_exam":      {},
	"rehabilitation":     {},
	"emergency":          {},
}

func validateMedicalDepartmentCode(code *string) error {
	if code == nil || strings.TrimSpace(*code) == "" {
		return nil
	}
	if _, ok := medicalDepartmentCodes[strings.TrimSpace(*code)]; !ok {
		return fmt.Errorf("invalid medical_department_code")
	}
	return nil
}

func normalizeMedicalDepartmentCode(code *string) *string {
	if code == nil {
		return nil
	}
	normalized := strings.TrimSpace(*code)
	if normalized == "" {
		return nil
	}
	return &normalized
}

func NewService(store *Store) *Service {
	return &Service{store: store}
}

// ListEmployees retrieves a paginated list of employees
func (s *Service) ListEmployees(ctx context.Context, req EmployeeListRequest) ([]*EmployeeResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	employees, total, err := s.store.ListEmployees(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*EmployeeResponse, len(employees))
	for i, e := range employees {
		responses[i] = toEmployeeResponse(e)
	}

	return responses, total, nil
}

// GetEmployee retrieves an employee by ID
func (s *Service) GetEmployee(ctx context.Context, id int64) (*EmployeeResponse, error) {
	employee, err := s.store.GetEmployeeByID(ctx, id)
	if err != nil {
		return nil, err
	}

	return toEmployeeResponse(employee), nil
}

// CreateEmployee creates a new employee
func (s *Service) CreateEmployee(ctx context.Context, req CreateEmployeeRequest) (*EmployeeResponse, error) {
	// Validate request
	if err := tenancy.RequirePositiveID("tenant_id", req.TenantID); err != nil {
		return nil, err
	}
	if req.Password == "" {
		return nil, fmt.Errorf("password is required")
	}
	if len(req.Password) < 6 {
		return nil, fmt.Errorf("password must be at least 6 characters")
	}
	if req.FullName == "" {
		return nil, fmt.Errorf("full_name is required")
	}
	if req.Phone == "" {
		return nil, fmt.Errorf("phone is required")
	}
	if err := validateMedicalDepartmentCode(req.MedicalDepartmentCode); err != nil {
		return nil, err
	}
	req.MedicalDepartmentCode = normalizeMedicalDepartmentCode(req.MedicalDepartmentCode)
	// Backward compatibility: historical tenants use phone as primary login ID.
	// If username is empty, default it to phone instead of blocking creation.
	if strings.TrimSpace(req.Username) == "" {
		req.Username = strings.TrimSpace(req.Phone)
	}

	// Hash password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("failed to hash password: %w", err)
	}

	employee, err := s.store.CreateEmployee(ctx, req.TenantID, req.Username, string(hashedPassword), req.FullName, req.Phone, req.Email, req.DepartmentID, req.MedicalDepartmentCode, req.IsAdmin)
	if err != nil {
		return nil, err
	}
	if req.IsAdmin {
		if err := permission.UpgradeInstitutionAdminGrants(ctx, s.store.pool, req.TenantID, employee.ID, 0); err != nil {
			return nil, fmt.Errorf("initialize institution admin permissions: %w", err)
		}
	}

	return toEmployeeResponse(employee), nil
}

// UpdateEmployee updates an employee
func (s *Service) UpdateEmployee(ctx context.Context, id int64, req UpdateEmployeeRequest) (*EmployeeResponse, error) {
	if err := validateMedicalDepartmentCode(req.MedicalDepartmentCode); err != nil {
		return nil, err
	}
	var current *Employee
	if req.IsAdmin != nil {
		existing, err := s.store.GetEmployeeByID(ctx, id)
		if err != nil {
			return nil, err
		}
		current = existing
		if !*req.IsAdmin && existing.IsAdmin {
			return nil, fmt.Errorf("暂不支持取消机构管理员身份")
		}
	}
	employee, err := s.store.UpdateEmployee(ctx, id, req)
	if err != nil {
		return nil, err
	}
	if req.IsAdmin != nil && *req.IsAdmin && current != nil && !current.IsAdmin {
		if err := permission.UpgradeInstitutionAdminGrants(ctx, s.store.pool, employee.TenantID, id, 0); err != nil {
			return nil, fmt.Errorf("upgrade institution admin permissions: %w", err)
		}
	}

	return toEmployeeResponse(employee), nil
}

// ResetPassword resets employee password
func (s *Service) ResetPassword(ctx context.Context, id int64, req ResetPasswordRequest) error {
	// Validate password
	if req.NewPassword == "" {
		return fmt.Errorf("new_password is required")
	}
	if len(req.NewPassword) < 6 {
		return fmt.Errorf("password must be at least 6 characters")
	}

	// Hash password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	return s.store.ResetEmployeePassword(ctx, id, string(hashedPassword))
}

// DeleteEmployee deletes an employee
func (s *Service) DeleteEmployee(ctx context.Context, id int64) error {
	return s.store.DeleteEmployee(ctx, id)
}

// toEmployeeResponse converts an Employee to EmployeeResponse
func toEmployeeResponse(e *Employee) *EmployeeResponse {
	return &EmployeeResponse{
		ID:                    e.ID,
		TenantID:              e.TenantID,
		Username:              e.Username,
		FullName:              e.FullName,
		Phone:                 e.Phone,
		Email:                 e.Email,
		DepartmentID:          e.DepartmentID,
		MedicalDepartmentCode: e.MedicalDepartmentCode,
		RoleCode:              e.RoleCode,
		Role:                  e.RoleName,
		SessionVersion:        e.SessionVersion,
		IsAdmin:               e.IsAdmin,
		IsActive:              e.IsActive,
		CreatedAt:             e.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:             e.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// writeAuditLog 记录机构基础动作日志（复用 system_action_logs，仅写关键字段）。
func (s *Service) writeAuditLog(ctx context.Context, tenantID, actorID int64, actorName, action, objectType string, objectID int64) {
	if s == nil || s.store == nil {
		return
	}
	_, _ = s.store.pool.Exec(ctx, `
		INSERT INTO system_action_logs (tenant_id, actor_id, actor_name, log_type, action_code, action_name, object_type, object_id, result)
		VALUES ($1, $2, $3, 'institution', $4, $4, $5, $6::text, 'success')
	`, tenantID, actorID, actorName, action, objectType, objectID)
}
