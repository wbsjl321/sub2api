package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"

	"github.com/gin-gonic/gin"
)

// RegisterWorkbenchEmbedRoutes 注册「AI Workbench 整站嵌入」的账号交接路由：
//
//	GET  /api/v1/embed/workbench/config    公开：是否启用 + iframe 路径（前端据此切模式）
//	POST /api/v1/embed/workbench/ticket    JWT + 身份校验限流：把用户 API Key 封成一次性 ticket
//	POST /api/v1/embed/workbench/exchange  服务间：X-Embed-Secret 换 ticket → 用户/余额/API Key
//
// 未配置 WORKBENCH_EMBED_SECRET 时三个端点都按 handler 里的开关返回 404（默认关闭）。
// ticket/exchange 都不挂 jwtAuth：前者是浏览器同源 JWT，后者是服务间共享密钥。
func RegisterWorkbenchEmbedRoutes(
	v1 *gin.RouterGroup,
	h *handler.WorkbenchEmbedHandler,
	jwtAuth middleware.JWTAuthMiddleware,
	panelRateLimiter *middleware.PanelRateLimiter,
) {
	if v1 == nil || h == nil {
		return
	}
	group := v1.Group("/embed/workbench")
	group.GET("/config", h.Config)
	group.POST("/exchange", h.Exchange)

	ticket := group.Group("/ticket")
	ticket.Use(gin.HandlerFunc(jwtAuth))
	if panelRateLimiter != nil {
		// 与创建 API Key / 二次查看授权同一个按用户桶（10 次/分钟）：ticket 请求带 key 明文，
		// 不能让被窃 JWT 拿来高频刷。
		ticket.Use(panelRateLimiter.KeyVerification())
	}
	ticket.POST("", h.CreateTicket)
}
