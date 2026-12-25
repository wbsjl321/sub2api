package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// scopeRecordingResolver 记录这次解析拿到的平台范围，并返回预置结果。
type scopeRecordingResolver struct {
	platform string
	ok       bool
	scope    []string
	calls    int
}

func (s *scopeRecordingResolver) UpstreamPlatformForModel(ctx context.Context, apiKey *service.APIKey, model string) (string, bool) {
	s.calls++
	s.scope = service.DispatchPlatformScopeFromContext(ctx)
	if s.ok {
		return s.platform, true
	}
	return "", false
}

func newScopeTestRouter(key *service.APIKey, resolver *scopeRecordingResolver) *gin.Engine {
	router := gin.New()
	router.Use(gin.HandlerFunc(servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		c.Set(string(servermiddleware.ContextKeyAPIKey), key)
		c.Next()
	})))
	router.Use(compositeTargetPlatformMiddlewareResolved(nil, resolver, true))
	return router
}

func newSmartRoutingOpenAIKey() *service.APIKey {
	primaryID := int64(21)
	return &service.APIKey{
		GroupID:       &primaryID,
		RouteGroupIDs: []int64{primaryID, 31},
		Group:         &service.Group{ID: primaryID, Platform: service.PlatformOpenAI},
	}
}

// 同步生图路径要把目标平台解析限制在 OpenAI/Grok，否则中转站挂在 Gemini 账号上的
// 同名模型会把请求解析成 gemini，imagesHandler 直接 404「Images API is not supported
// for this platform」。
func TestImagesRoutesResolveTargetPlatformWithinImagesScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resolver := &scopeRecordingResolver{platform: service.PlatformOpenAI, ok: true}
	router := newScopeTestRouter(newSmartRoutingOpenAIKey(), resolver)
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		router.POST(path, func(c *gin.Context) {
			require.Equal(t, []string{service.PlatformGrok, service.PlatformOpenAI}, resolver.scope)
			require.Equal(t, service.PlatformOpenAI, getGroupPlatform(c))
			c.Status(http.StatusNoContent)
		})
	}

	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gemini-nano-banana-3","size":"6048x10752"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code, path)
	}
}

// 其它端点不带范围：解析行为与修复前一致（模型名/账号目录该判 gemini 还是 gemini）。
func TestNonImageRoutesKeepUnscopedTargetPlatformResolution(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resolver := &scopeRecordingResolver{platform: service.PlatformGemini, ok: true}
	router := newScopeTestRouter(newSmartRoutingOpenAIKey(), resolver)
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		require.Nil(t, resolver.scope)
		require.Equal(t, service.PlatformGemini, getGroupPlatform(c))
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-nano-banana-3"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestGatewayDispatchPlatformScope(t *testing.T) {
	require.Equal(t, []string{service.PlatformOpenAI, service.PlatformGrok}, gatewayDispatchPlatformScope("/v1/images/generations"))
	require.Equal(t, []string{service.PlatformOpenAI, service.PlatformGrok}, gatewayDispatchPlatformScope("/v1/images/edits"))
	require.Nil(t, gatewayDispatchPlatformScope("/v1/images/generations/async"))
	require.Nil(t, gatewayDispatchPlatformScope("/v1/chat/completions"))
	require.Nil(t, gatewayDispatchPlatformScope("/v1beta/models/gemini-nano-banana-3:generateContent"))
}
