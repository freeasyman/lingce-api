package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/freeasyman/lingce-api/internal/permission"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/sms"
)

type Service struct {
	store          *Store
	captchaStore   *CaptchaStore
	smsClient      *sms.AliyunClient
	jwtSecret      string
	jwtExpiryHours int
	// 测试用固定验证码旁路（仅 env=test + 显式配置时生效）
	appEnv          string
	testCaptchaCode string
}

// SetTestCaptchaBypass 配置测试验证码旁路。
// 只有 env 为 test 且 code 非空时才可能生效，其余情况一律关闭。
func (s *Service) SetTestCaptchaBypass(env, code string) {
	s.appEnv = env
	s.testCaptchaCode = code
	if s.TestCaptchaBypassEnabled() {
		slog.Warn("⚠️  测试验证码旁路已启用：登录接受固定验证码", "env", env)
	}
}

// TestCaptchaBypassEnabled 是否处于测试旁路状态。
func (s *Service) TestCaptchaBypassEnabled() bool {
	return s.testCaptchaCode != "" && strings.EqualFold(s.appEnv, "test")
}

// testCaptchaBypass 校验传入验证码是否命中测试固定值。
func (s *Service) testCaptchaBypass(code string) bool {
	if !s.TestCaptchaBypassEnabled() || code == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(code), []byte(s.testCaptchaCode)) == 1
}

func (s *Service) RecordInstitutionSystemActionLog(ctx context.Context, input InstitutionSystemActionLogInput) error {
	return s.store.RecordInstitutionSystemActionLog(ctx, input)
}

func NewService(store *Store, smsClient *sms.AliyunClient, jwtSecret string, jwtExpiryHours int) *Service {
	return &Service{
		store:          store,
		captchaStore:   NewCaptchaStore(),
		smsClient:      smsClient,
		jwtSecret:      jwtSecret,
		jwtExpiryHours: jwtExpiryHours,
	}
}

func (s *Service) resolveInstitutionRoleCode(ctx context.Context, tenantID, employeeID int64) string {
	roleCode, err := s.store.GetLatestEmployeeRoleCode(ctx, tenantID, employeeID)
	if err != nil {
		return ""
	}
	return roleCode
}

func (s *Service) isInstitutionAdmin(ctx context.Context, tenantID, employeeID int64) bool {
	admin, err := permission.IsInstitutionAdmin(ctx, s.store.pool, tenantID, employeeID)
	return err == nil && admin
}

// LoginAdmin authenticates an operations admin
func (s *Service) LoginAdmin(ctx context.Context, username, password string) (*LoginResponse, error) {
	admin, err := s.store.GetAdminByUsername(ctx, username)
	if err != nil {
		return nil, fmt.Errorf("invalid credentials")
	}

	if !admin.IsActive {
		return nil, fmt.Errorf("account is inactive")
	}

	// Verify password (try bcrypt first, fallback to SHA256 for old passwords)
	if !s.verifyPassword(password, admin.PasswordHash) {
		return nil, fmt.Errorf("invalid credentials")
	}

	// Generate JWT token
	token, expiresAt, err := auth.GenerateToken(
		s.jwtSecret,
		admin.ID,
		auth.UserTypeAdmin,
		nil,
		admin.SessionVersion,
		s.jwtExpiryHours,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate token: %w", err)
	}

	return &LoginResponse{
		Token:       token,
		AccessToken: token,
		TokenType:   "bearer",
		UserType:    string(auth.UserTypeAdmin),
		UserID:      admin.ID,
		Username:    admin.Username,
		ExpiresAt:   expiresAt,
		User: &LoginUser{
			ID:       admin.ID,
			Name:     firstNonEmpty(admin.RealName, admin.Username, admin.Phone),
			Phone:    admin.Phone,
			Role:     string(auth.UserTypeAdmin),
			TenantID: nil,
		},
		UserInfo: map[string]interface{}{
			"name":       firstNonEmpty(admin.RealName, admin.Username, admin.Phone),
			"real_name":  admin.RealName,
			"email":      admin.Email,
			"phone":      admin.Phone,
			"menu_codes": admin.MenuCodes,
		},
	}, nil
}

// LoginEmployee authenticates an institution employee
func (s *Service) LoginEmployee(ctx context.Context, username, password string, tenantID int64, expiryHours int, entry string) (*LoginResponse, error) {
	if tenantID == 0 {
		options, optErr := s.store.ListEmployeeTenantOptionsByLoginID(ctx, username)
		if optErr != nil {
			return nil, fmt.Errorf("invalid credentials")
		}
		if len(options) == 0 {
			return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
		}

		activeOptions := make([]TenantOption, 0, len(options))
		for _, option := range options {
			if option.IsActive {
				activeOptions = append(activeOptions, option)
			}
		}

		if len(activeOptions) == 0 {
			return nil, newUnauthorizedError("TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问")
		}
		if len(activeOptions) > 1 {
			return nil, newTenantSelectionRequiredError(activeOptions)
		}

		tenantID = activeOptions[0].TenantID
	}

	// Verify tenant is active
	tenant, err := s.store.GetTenantByID(ctx, tenantID)
	if err != nil {
		return nil, newUnauthorizedError("INVALID_TENANT", "invalid tenant")
	}

	if !tenant.IsActive {
		return nil, newUnauthorizedError("TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问")
	}

	if authErr := s.checkEntryAccess(ctx, tenant, time.Now(), entry); authErr != nil {
		return nil, authErr
	}

	// Get employee
	employee, err := s.store.GetEmployeeByUsername(ctx, username, tenantID)
	if err != nil {
		if errors.Is(err, errAmbiguousEmployeeLogin) {
			return nil, newAuthError(409, "AMBIGUOUS_LOGIN_ID", "multiple employees match this login identifier in the selected tenant", nil)
		}
		// Distinguish tenant mismatch from credential errors for better troubleshooting.
		anyTenantEmployee, anyErr := s.store.GetEmployeeByLoginAnyTenant(ctx, username)
		if anyErr == nil && anyTenantEmployee != nil && anyTenantEmployee.TenantID != tenantID {
			return nil, newUnauthorizedError("TENANT_MISMATCH", "tenant mismatch")
		}
		return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
	}

	if !employee.IsActive {
		return nil, newUnauthorizedError("ACCOUNT_INACTIVE", "account is inactive")
	}

	// Verify password
	if !s.verifyPassword(password, employee.PasswordHash) {
		return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
	}

	// Generate JWT token
	if expiryHours <= 0 {
		expiryHours = s.jwtExpiryHours
	}
	token, expiresAt, err := auth.GenerateTokenWithEntry(
		s.jwtSecret,
		employee.ID,
		auth.UserTypeEmployee,
		&employee.TenantID,
		employee.SessionVersion,
		expiryHours,
		entry,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate token: %w", err)
	}

	roleCode := s.resolveInstitutionRoleCode(ctx, employee.TenantID, employee.ID)
	roleName, _ := s.store.GetLatestEmployeeRoleName(ctx, employee.TenantID, employee.ID)
	isAdmin := s.isInstitutionAdmin(ctx, employee.TenantID, employee.ID)
	departmentName := ""
	if employee.DepartmentID != nil && *employee.DepartmentID > 0 {
		departmentName, _ = s.store.GetDepartmentName(ctx, employee.TenantID, *employee.DepartmentID)
	}

	if err := s.store.RecordEmployeeLoginEvent(ctx, employee.TenantID, employee.ID, "institution_web", "", ""); err != nil {
		return nil, fmt.Errorf("failed to persist login event: %w", err)
	}

	return &LoginResponse{
		Token:       token,
		AccessToken: token,
		TokenType:   "bearer",
		UserType:    string(auth.UserTypeEmployee),
		UserID:      employee.ID,
		Username:    employee.Username,
		TenantID:    &employee.TenantID,
		ExpiresAt:   expiresAt,
		User: &LoginUser{
			ID:             employee.ID,
			Name:           firstNonEmpty(employee.FullName, employee.Name, employee.Username, employee.Phone),
			Phone:          employee.Phone,
			Role:           firstNonEmpty(roleName, roleCode, string(auth.UserTypeEmployee)),
			RoleCode:       roleCode,
			RoleName:       roleName,
			IsAdmin:        isAdmin,
			DepartmentName: departmentName,
			TenantID:       &employee.TenantID,
			TenantName:     &tenant.Name,
		},
		UserInfo: map[string]interface{}{
			"name":                    firstNonEmpty(employee.FullName, employee.Name, employee.Username, employee.Phone),
			"real_name":               employee.FullName,
			"full_name":               employee.FullName,
			"phone":                   employee.Phone,
			"email":                   employee.Email,
			"department_id":           employee.DepartmentID,
			"medical_department_code": employee.MedicalDepartmentCode,
			"role_code":               roleCode,
			"role_name":               roleName,
			"is_admin":                isAdmin,
		},
	}, nil
}

// LoginMobile authenticates a mobile employee (session isolated)
func (s *Service) LoginMobile(ctx context.Context, username, password string, tenantID int64) (*LoginResponse, error) {
	if tenantID == 0 {
		options, optErr := s.store.ListEmployeeTenantOptionsByLoginID(ctx, username)
		if optErr != nil {
			return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
		}
		if len(options) == 0 {
			return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
		}

		activeOptions := make([]TenantOption, 0, len(options))
		for _, option := range options {
			if option.IsActive {
				activeOptions = append(activeOptions, option)
			}
		}

		if len(activeOptions) == 0 {
			return nil, newUnauthorizedError("TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问")
		}
		if len(activeOptions) > 1 {
			return nil, newTenantSelectionRequiredError(activeOptions)
		}

		tenantID = activeOptions[0].TenantID
	}

	tenant, err := s.store.GetTenantByID(ctx, tenantID)
	if err != nil {
		return nil, newUnauthorizedError("INVALID_TENANT", "invalid tenant")
	}

	if !tenant.IsActive {
		return nil, newUnauthorizedError("TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问")
	}

	if authErr := s.checkEntryAccess(ctx, tenant, time.Now(), auth.EntryMobile); authErr != nil {
		return nil, authErr
	}

	employee, err := s.store.GetEmployeeByUsername(ctx, username, tenantID)
	if err != nil {
		if errors.Is(err, errAmbiguousEmployeeLogin) {
			return nil, newAuthError(409, "AMBIGUOUS_LOGIN_ID", "multiple employees match this login identifier in the selected tenant", nil)
		}
		anyTenantEmployee, anyErr := s.store.GetEmployeeByLoginAnyTenant(ctx, username)
		if anyErr == nil && anyTenantEmployee != nil && anyTenantEmployee.TenantID != tenantID {
			return nil, newUnauthorizedError("TENANT_MISMATCH", "tenant mismatch")
		}
		return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
	}

	if !employee.IsActive {
		return nil, newUnauthorizedError("ACCOUNT_INACTIVE", "account is inactive")
	}

	if !s.verifyPassword(password, employee.PasswordHash) {
		return nil, newUnauthorizedError("INVALID_CREDENTIALS", "invalid credentials")
	}

	if err := s.store.RecordEmployeeLoginEvent(ctx, employee.TenantID, employee.ID, "mobile", "", ""); err != nil {
		return nil, fmt.Errorf("failed to persist login event: %w", err)
	}

	token, expiresAt, err := auth.GenerateTokenWithEntry(
		s.jwtSecret,
		employee.ID,
		auth.UserTypeMobile,
		&employee.TenantID,
		employee.SessionVersion,
		s.jwtExpiryHours,
		auth.EntryMobile,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate token: %w", err)
	}

	roleCode := s.resolveInstitutionRoleCode(ctx, employee.TenantID, employee.ID)
	isAdmin := s.isInstitutionAdmin(ctx, employee.TenantID, employee.ID)
	departmentName := ""
	if employee.DepartmentID != nil && *employee.DepartmentID > 0 {
		departmentName, _ = s.store.GetDepartmentName(ctx, employee.TenantID, *employee.DepartmentID)
	}

	return &LoginResponse{
		Token:       token,
		AccessToken: token,
		TokenType:   "bearer",
		UserType:    string(auth.UserTypeMobile),
		UserID:      employee.ID,
		Username:    employee.Username,
		TenantID:    &employee.TenantID,
		ExpiresAt:   expiresAt,
		User: &LoginUser{
			ID:             employee.ID,
			Name:           firstNonEmpty(employee.FullName, employee.Name, employee.Username, employee.Phone),
			Phone:          employee.Phone,
			Role:           firstNonEmpty(roleCode, string(auth.UserTypeMobile)),
			RoleCode:       roleCode,
			IsAdmin:        isAdmin,
			DepartmentName: departmentName,
			TenantID:       &employee.TenantID,
			TenantName:     &tenant.Name,
		},
		UserInfo: map[string]interface{}{
			"name":      firstNonEmpty(employee.FullName, employee.Name, employee.Username, employee.Phone),
			"real_name": employee.FullName,
			"full_name": employee.FullName,
			"phone":     employee.Phone,
			"role_code": roleCode,
			"is_admin":  isAdmin,
		},
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// verifyPassword checks password against hash (bcrypt or legacy SHA256)
func (s *Service) verifyPassword(password, hash string) bool {
	// Try bcrypt first
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err == nil {
		return true
	}

	// Fallback to SHA256 for old passwords
	sha256Hash := sha256.Sum256([]byte(password))
	sha256Hex := hex.EncodeToString(sha256Hash[:])
	return sha256Hex == hash
}

// GetMe retrieves current user information
func (s *Service) GetMe(ctx context.Context, userID int64, userType auth.UserType, tenantID *int64) (*MeResponse, error) {
	switch userType {
	case auth.UserTypeAdmin:
		admin, err := s.store.GetAdminByID(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("failed to get admin: %w", err)
		}

		return &MeResponse{
			UserID:    admin.ID,
			UserType:  string(auth.UserTypeAdmin),
			Username:  admin.Username,
			MenuCodes: admin.MenuCodes,
			UserInfo: map[string]interface{}{
				"name":      firstNonEmpty(admin.RealName, admin.Username, admin.Phone),
				"real_name": admin.RealName,
				"email":     admin.Email,
				"phone":     admin.Phone,
				"org_id":    admin.OrgID,
				"org_name":  admin.OrgName,
				"org_type":  admin.OrgType,
				"is_active": admin.IsActive,
			},
		}, nil

	case auth.UserTypeEmployee, auth.UserTypeMobile:
		if tenantID == nil {
			return nil, fmt.Errorf("tenant_id is required for employee")
		}

		employee, err := s.store.GetEmployeeByID(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("failed to get employee: %w", err)
		}
		roleCode := employee.RoleCode
		isAdmin := s.isInstitutionAdmin(ctx, employee.TenantID, employee.ID)
		me := &MeResponse{
			UserID:   employee.ID,
			UserType: string(userType),
			Username: employee.Username,
			TenantID: &employee.TenantID,
			UserInfo: map[string]interface{}{
				"name":                    firstNonEmpty(employee.FullName, employee.Name, employee.Username, employee.Phone),
				"full_name":               employee.FullName,
				"phone":                   employee.Phone,
				"email":                   employee.Email,
				"department_id":           employee.DepartmentID,
				"medical_department_code": employee.MedicalDepartmentCode,
				"is_active":               employee.IsActive,
				"role_code":               roleCode,
				"is_admin":                isAdmin,
			},
		}
		return me, nil

	default:
		return nil, fmt.Errorf("unknown user type")
	}
}

// checkEntryAccess 按登录入口判断机构可用性：
// 门户（新产品）要求 is_active、合同覆盖今天且至少 1 个产品 ProductActive；
// 机构端/移动端（老产品）看 tenants 老有效期，与旧版一致。
func (s *Service) checkEntryAccess(ctx context.Context, tenant *Tenant, now time.Time, entry string) *AuthError {
	// 停用机构一律拒绝（与计费闸门/中间件同口径；paused_at 不再参与判定）。
	if !tenant.IsActive {
		return newUnauthorizedError("TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问")
	}
	if entry == auth.EntryPortal {
		ok, err := contract.CanAccess(ctx, s.store.pool, tenant.ID, now)
		if err != nil {
			return newAuthError(500, "TENANT_CHECK_FAILED", "tenant validity check failed", nil)
		}
		if !ok {
			hasPeriods, err := contract.HasPeriods(ctx, s.store.pool, tenant.ID)
			if err != nil {
				return newAuthError(500, "TENANT_CHECK_FAILED", "tenant validity check failed", nil)
			}
			if hasPeriods {
				return newUnauthorizedError("SUBSCRIPTION_EXPIRED", "服务已到期，请联系您的专属顾问续费")
			}
			return newUnauthorizedError("NEW_PRODUCT_NOT_OPENED", "机构未开通新产品，请联系顾问开通试用")
		}
		// 合同覆盖今天还不够：必须有至少 1 个产品满足 contract.ProductActive（唯一口径），
		// 否则门户没有任何可进入的产品，直接拒绝登录并给出明确引导。
		hasProduct, err := contract.AnyProductActive(ctx, s.store.pool, tenant.ID, now)
		if err != nil {
			return newAuthError(500, "TENANT_CHECK_FAILED", "tenant validity check failed", nil)
		}
		if !hasProduct {
			return newUnauthorizedError("NO_ACTIVE_PRODUCT", "当前没有可用产品，请联系顾问开通或续费")
		}
		return nil
	}
	// 老产品：合同优先、老表兜底。
	// 有服务期记录的租户按合同判定（避免「已续费但 tenants.valid_to 没同步」被误拒）；
	// 没有服务期记录的纯老客户仍看 tenants.valid_to，行为不变。
	hasPeriods, err := contract.HasPeriods(ctx, s.store.pool, tenant.ID)
	if err != nil {
		return newAuthError(500, "TENANT_CHECK_FAILED", "tenant validity check failed", nil)
	}
	if hasPeriods {
		ok, err := contract.CanAccess(ctx, s.store.pool, tenant.ID, now)
		if err != nil {
			return newAuthError(500, "TENANT_CHECK_FAILED", "tenant validity check failed", nil)
		}
		if !ok {
			return newUnauthorizedError("SUBSCRIPTION_EXPIRED", "tenant subscription expired")
		}
		return nil
	}
	if tenant.ValidTo != nil && tenant.ValidTo.Before(now) {
		return newUnauthorizedError("SUBSCRIPTION_EXPIRED", "tenant subscription expired")
	}
	return nil
}

// ChangePassword changes user password
func (s *Service) ChangePassword(ctx context.Context, userID int64, userType auth.UserType, oldPassword, newPassword string) error {
	// Validate new password
	if len(newPassword) < 6 {
		return fmt.Errorf("password must be at least 6 characters")
	}

	switch userType {
	case auth.UserTypeAdmin:
		admin, err := s.store.GetAdminByID(ctx, userID)
		if err != nil {
			return fmt.Errorf("failed to get admin: %w", err)
		}

		// Verify old password
		if !s.verifyPassword(oldPassword, admin.PasswordHash) {
			return fmt.Errorf("invalid old password")
		}

		// Hash new password with bcrypt
		hashedPassword, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
		if err != nil {
			return fmt.Errorf("failed to hash password: %w", err)
		}

		// Update password and increment session version
		if err := s.store.UpdateAdminPassword(ctx, userID, string(hashedPassword)); err != nil {
			return fmt.Errorf("failed to update password: %w", err)
		}

		return nil

	case auth.UserTypeEmployee, auth.UserTypeMobile:
		employee, err := s.store.GetEmployeeByID(ctx, userID)
		if err != nil {
			return fmt.Errorf("failed to get employee: %w", err)
		}

		// Verify old password
		if !s.verifyPassword(oldPassword, employee.PasswordHash) {
			return fmt.Errorf("invalid old password")
		}

		// Hash new password with bcrypt
		hashedPassword, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
		if err != nil {
			return fmt.Errorf("failed to hash password: %w", err)
		}

		// Update password and increment session version
		if err := s.store.UpdateEmployeePassword(ctx, userID, string(hashedPassword)); err != nil {
			return fmt.Errorf("failed to update password: %w", err)
		}

		return nil

	default:
		return fmt.Errorf("unknown user type")
	}
}

// SendSMSCode sends a SMS verification code
func (s *Service) SendSMSCode(ctx context.Context, phone string) error {
	// Generate 6-digit code
	code := generateSMSCode(6)

	// Send SMS
	if err := s.smsClient.SendCode(phone, code); err != nil {
		return fmt.Errorf("failed to send SMS: %w", err)
	}

	// Save code to database with 5 minute expiration
	expiresAt := time.Now().Add(5 * time.Minute).Unix()
	if err := s.store.SaveSMSCode(ctx, phone, code, expiresAt); err != nil {
		return fmt.Errorf("failed to save SMS code: %w", err)
	}

	return nil
}

// LoginSMS authenticates a mobile employee via SMS code
func (s *Service) LoginSMS(ctx context.Context, phone, code string) (*LoginResponse, error) {
	// Verify SMS code
	valid, err := s.store.VerifySMSCode(ctx, phone, code)
	if err != nil {
		return nil, fmt.Errorf("failed to verify SMS code: %w", err)
	}
	if !valid {
		return nil, fmt.Errorf("invalid or expired SMS code")
	}

	// Get employee by phone
	employee, err := s.store.GetEmployeeByPhone(ctx, phone)
	if err != nil {
		return nil, fmt.Errorf("employee not found")
	}

	if !employee.IsActive {
		return nil, fmt.Errorf("account is inactive")
	}

	// Verify tenant
	tenant, err := s.store.GetTenantByID(ctx, employee.TenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant")
	}

	if !tenant.IsActive {
		return nil, fmt.Errorf("机构已停用，请联系灵策运营或您的专属顾问")
	}

	if authErr := s.checkEntryAccess(ctx, tenant, time.Now(), auth.EntryMobile); authErr != nil {
		return nil, fmt.Errorf("%s", authErr.Message)
	}

	// Generate JWT token with mobile user type
	token, expiresAt, err := auth.GenerateTokenWithEntry(
		s.jwtSecret,
		employee.ID,
		auth.UserTypeMobile,
		&employee.TenantID,
		employee.SessionVersion,
		s.jwtExpiryHours,
		auth.EntryMobile,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate token: %w", err)
	}

	roleCode := s.resolveInstitutionRoleCode(ctx, employee.TenantID, employee.ID)

	return &LoginResponse{
		Token:       token,
		AccessToken: token,
		TokenType:   "bearer",
		UserType:    string(auth.UserTypeMobile),
		UserID:      employee.ID,
		Username:    employee.Username,
		TenantID:    &employee.TenantID,
		ExpiresAt:   expiresAt,
		User: &LoginUser{
			ID:         employee.ID,
			Name:       employee.Username,
			Phone:      employee.Phone,
			Role:       firstNonEmpty(roleCode, string(auth.UserTypeMobile)),
			TenantID:   &employee.TenantID,
			TenantName: &tenant.Name,
		},
		UserInfo: map[string]interface{}{
			"full_name": employee.FullName,
			"phone":     employee.Phone,
			"role_code": roleCode,
		},
	}, nil
}

// generateSMSCode generates a random numeric code
func generateSMSCode(length int) string {
	code := make([]byte, length)
	for i := range code {
		n, _ := rand.Int(rand.Reader, big.NewInt(10))
		code[i] = byte('0' + n.Int64())
	}
	return string(code)
}
