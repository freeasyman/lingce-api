package recording

import (
	"context"
	"fmt"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
)

// isPlatformAdminClaims 判断调用方是否是平台运营管理员。
// 平台运营管理员不绑定租户；绑定租户的 admin token 按机构侧处理，
// 以免机构后台误用平台 token 后仍然看到被屏蔽录音。
func isPlatformAdminClaims(claims *auth.Claims) bool {
	return claims != nil && claims.UserType == auth.UserTypeAdmin && (claims.TenantID == nil || *claims.TenantID <= 0)
}

func isPlatformAdminContext(ctx context.Context) bool {
	return isPlatformAdminClaims(middleware.GetUserClaims(ctx))
}

// recordingVisibilityClause 返回 recordings 表的可见性条件。
//
// 对客户端/机构端，屏蔽录音与真正删除一样不可见；平台运营管理员可以继续
// 查看“对机构屏蔽”的录音（hidden_from_institution = TRUE），但看不到真正删除的录音。
func recordingVisibilityClause(ctx context.Context, alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if isPlatformAdminContext(ctx) {
		return fmt.Sprintf("(%sdeleted_at IS NULL OR %shidden_from_institution = TRUE)", prefix, prefix)
	}
	return fmt.Sprintf("%sdeleted_at IS NULL", prefix)
}
