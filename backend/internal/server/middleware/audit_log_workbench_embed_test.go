//go:build unit

package middleware

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// AI Workbench 嵌入交接的两条路由请求体都带凭据（用户 API Key 明文 / 可换 key 的 ticket），
// 整体不入审计库；这里钉住登记，防止以后有人删掉 omit 或改了路径。
func TestWorkbenchEmbedRoutesOmitAuditBodies(t *testing.T) {
	for _, route := range []string{
		"POST /api/v1/embed/workbench/ticket",
		"POST /api/v1/embed/workbench/exchange",
	} {
		_, omitted := auditBodyOmittedRoutes[route]
		require.Truef(t, omitted, "%s must omit its credential-bearing body from audit logs", route)
	}
}
