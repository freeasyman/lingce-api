package middleware

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Shared contextKey type for all middleware
type contextKey string

const (
	userClaimsKey contextKey = "user_claims"
)

var authValidationPool *pgxpool.Pool

// runtimeSessionStatus 区分「登录失效」和「机构不可用」，避免前端把三件事混成一句。
type runtimeSessionStatus int

const (
	runtimeSessionOK runtimeSessionStatus = iota
	runtimeSessionInvalid
	runtimeSessionTenantInactive
	runtimeSessionSubscriptionExpired
	runtimeSessionNoActiveProduct
)

// SetAuthValidationPool configures the DB pool for runtime token validity checks.
func SetAuthValidationPool(pool *pgxpool.Pool) {
	authValidationPool = pool
}

// Auth middleware validates JWT token
func Auth(jwtSecret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Extract token from Authorization header
			authHeader := r.Header.Get("Authorization")
			// 下载类接口 / websocket 允许用 query 里的 access_token（导航式下载无法带 header）
			if authHeader == "" && (strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || strings.Contains(r.URL.Path, "/actions/export") || strings.Contains(r.URL.Path, "/content-images/proxy") || strings.Contains(r.URL.Path, "/generation-stream")) {
				if token := strings.TrimSpace(r.URL.Query().Get("access_token")); token != "" {
					authHeader = "Bearer " + token
				}
			}
			if authHeader == "" {
				httputil.WriteUnauthorized(w, "Missing authorization header")
				return
			}

			// Check Bearer prefix
			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || parts[0] != "Bearer" {
				httputil.WriteUnauthorized(w, "Invalid authorization header format")
				return
			}

			tokenString := parts[1]

			// Parse and validate token
			claims, err := auth.ParseToken(jwtSecret, tokenString)
			if err != nil {
				httputil.WriteUnauthorized(w, "Invalid or expired token")
				return
			}
			valid, err := validateRuntimeClaims(r.Context(), claims)
			if err != nil {
				// 数据库不可用等基础设施故障不是「登录失效」。返回 401 会让前端清空
				// 登录态并把用户踢回登录页（例如开发库连接数耗尽时整页请求随机 401）。
				slog.Error("auth session validation failed", "user_id", claims.UserID, "user_type", claims.UserType, "error", err)
				httputil.WriteError(w, http.StatusServiceUnavailable, "SESSION_CHECK_UNAVAILABLE", "服务暂时不可用，请稍后重试", nil)
				return
			}
			switch valid {
			case runtimeSessionInvalid:
				httputil.WriteUnauthorized(w, "登录已失效，请重新登录")
				return
			case runtimeSessionTenantInactive:
				httputil.WriteError(w, http.StatusForbidden, "TENANT_INACTIVE", "机构已停用，请联系灵策运营或您的专属顾问", nil)
				return
			case runtimeSessionSubscriptionExpired:
				httputil.WriteError(w, http.StatusForbidden, "SUBSCRIPTION_EXPIRED", "服务已到期，请联系您的专属顾问续费", nil)
				return
			case runtimeSessionNoActiveProduct:
				httputil.WriteError(w, http.StatusForbidden, "NO_ACTIVE_PRODUCT", "当前没有可用产品，请联系顾问开通或续费", nil)
				return
			}

			// Add claims to context
			ctx := context.WithValue(r.Context(), userClaimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// validateRuntimeClaims 按 token 里的会话版本与账号状态校验会话是否仍然有效。
// 返回 invalid 表示登录失效；tenant inactive / subscription expired 分别表示机构停用与服务到期；
// 返回 error 表示校验过程本身失败（数据库不可用等），调用方应视为临时故障而非登出。
func validateRuntimeClaims(ctx context.Context, claims *auth.Claims) (runtimeSessionStatus, error) {
	if authValidationPool == nil || claims == nil {
		return runtimeSessionOK, nil
	}

	switch claims.UserType {
	case auth.UserTypeAdmin:
		var sessionVersion int
		var isActive bool
		err := authValidationPool.QueryRow(ctx, `
			SELECT COALESCE(session_version, 1) AS session_version,
			       CASE WHEN lower(COALESCE(is_active::text, 'true')) IN ('1', 't', 'true', 'yes') THEN true ELSE false END AS is_active
			FROM operations_admins
			WHERE id = $1
		`, claims.UserID).Scan(&sessionVersion, &isActive)
		if err != nil {
			if err == pgx.ErrNoRows {
				return runtimeSessionInvalid, nil
			}
			return runtimeSessionInvalid, fmt.Errorf("admin session invalid: %w", err)
		}
		if !isActive || sessionVersion != claims.SessionVersion {
			return runtimeSessionInvalid, nil
		}
		return runtimeSessionOK, nil

	case auth.UserTypeEmployee, auth.UserTypeMobile:
		if claims.TenantID == nil || *claims.TenantID <= 0 {
			return runtimeSessionInvalid, nil
		}
		// 会话校验与服务期校验彼此独立，并发执行：远程库每次往返约 70-90ms。
		var (
			sessionVersion int
			employeeActive bool
			tenantActive   bool
			tenantAllowed  bool
			empErr         error
			wg             sync.WaitGroup
		)
		if claims.Entry == auth.EntryPortal {
			// 门户（新产品）：服务期看合同行，并要求至少 1 个产品 ProductActive（与登录 gate 同口径）。
			var (
				canAccess  bool
				accessErr  error
				hasProduct bool
				productErr error
			)
			wg.Add(3)
			go func() {
				defer wg.Done()
				empErr = authValidationPool.QueryRow(ctx, `
			SELECT COALESCE(e.session_version, 1) AS session_version,
			       CASE WHEN lower(COALESCE(e.is_active::text, 'true')) IN ('1', 't', 'true', 'yes') THEN true ELSE false END AS employee_active,
			       CASE WHEN t.is_active::text IN ('1','t','true','TRUE') THEN true ELSE false END AS tenant_active
			FROM employees e
			JOIN tenants t ON t.id = e.tenant_id
			WHERE e.id = $1
			  AND e.tenant_id = $2
			  AND e.deleted_at IS NULL
			  AND t.deleted_at IS NULL
		`, claims.UserID, *claims.TenantID).Scan(&sessionVersion, &employeeActive, &tenantActive)
			}()
			go func() {
				defer wg.Done()
				canAccess, accessErr = contract.CanAccess(ctx, authValidationPool, *claims.TenantID, time.Now())
			}()
			go func() {
				defer wg.Done()
				hasProduct, productErr = contract.AnyProductActive(ctx, authValidationPool, *claims.TenantID, time.Now())
			}()
			wg.Wait()
			if empErr != nil {
				if empErr == pgx.ErrNoRows {
					return runtimeSessionInvalid, nil
				}
				return runtimeSessionInvalid, fmt.Errorf("employee session invalid: %w", empErr)
			}
			if !employeeActive || sessionVersion != claims.SessionVersion {
				return runtimeSessionInvalid, nil
			}
			if !tenantActive {
				return runtimeSessionTenantInactive, nil
			}
			if accessErr != nil {
				return runtimeSessionInvalid, fmt.Errorf("tenant validity check failed: %w", accessErr)
			}
			if !canAccess {
				return runtimeSessionSubscriptionExpired, nil
			}
			if productErr != nil {
				return runtimeSessionInvalid, fmt.Errorf("product validity check failed: %w", productErr)
			}
			if !hasProduct {
				return runtimeSessionNoActiveProduct, nil
			}
			return runtimeSessionOK, nil
		}
		// 机构端/移动端（老产品）：合同优先、老表兜底，与计费闸门/登录同口径。
		// 有服务期记录按合同判定；没有服务期记录才回退 tenants.valid_to。
		err := authValidationPool.QueryRow(ctx, `
			SELECT COALESCE(e.session_version, 1) AS session_version,
			       CASE WHEN lower(COALESCE(e.is_active::text, 'true')) IN ('1', 't', 'true', 'yes') THEN true ELSE false END AS employee_active,
			       CASE WHEN t.is_active::text IN ('1','t','true','TRUE') THEN true ELSE false END AS tenant_active,
			       CASE
			         WHEN EXISTS (SELECT 1 FROM subscription_periods sp WHERE sp.tenant_id = t.id)
			           THEN EXISTS (
			                  SELECT 1 FROM subscription_periods sp
			                  WHERE sp.tenant_id = t.id
			                    AND sp.status = 'active'
			                    AND sp.started_on <= CURRENT_DATE
			                    AND sp.expired_on >= CURRENT_DATE
			                )
			         ELSE COALESCE(t.valid_to, t.service_expired_on) > NOW()
			       END AS tenant_allowed
			FROM employees e
			JOIN tenants t ON t.id = e.tenant_id
			WHERE e.id = $1
			  AND e.tenant_id = $2
			  AND e.deleted_at IS NULL
			  AND t.deleted_at IS NULL
		`, claims.UserID, *claims.TenantID).Scan(&sessionVersion, &employeeActive, &tenantActive, &tenantAllowed)
		if err != nil {
			if err == pgx.ErrNoRows {
				return runtimeSessionInvalid, nil
			}
			return runtimeSessionInvalid, fmt.Errorf("employee session invalid: %w", err)
		}
		if !employeeActive || sessionVersion != claims.SessionVersion {
			return runtimeSessionInvalid, nil
		}
		if !tenantActive {
			return runtimeSessionTenantInactive, nil
		}
		if !tenantAllowed {
			return runtimeSessionSubscriptionExpired, nil
		}
		return runtimeSessionOK, nil
	}

	return runtimeSessionOK, nil
}

// GetUserClaims retrieves user claims from context
func GetUserClaims(ctx context.Context) *auth.Claims {
	if claims, ok := ctx.Value(userClaimsKey).(*auth.Claims); ok {
		return claims
	}
	return nil
}

// GetUserID retrieves user ID from context
func GetUserID(ctx context.Context) int64 {
	if claims := GetUserClaims(ctx); claims != nil {
		return claims.UserID
	}
	return 0
}

// GetTenantID retrieves tenant ID from context
func GetTenantID(ctx context.Context) *int64 {
	if claims := GetUserClaims(ctx); claims != nil {
		return claims.TenantID
	}
	return nil
}

// GetUserType retrieves user type from context
func GetUserType(ctx context.Context) auth.UserType {
	if claims := GetUserClaims(ctx); claims != nil {
		return claims.UserType
	}
	return ""
}
