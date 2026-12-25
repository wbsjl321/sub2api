package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// newNanoBananaRouteFixture 复现线上配置：智能路由 Key 绑两个分组，
//   - group 21「AAA生图」：openai 平台、api_key 账号不写 model_mapping（目录未知，
//     靠 GATEWAY_OPENAI_IMAGES_EXTRA_MODEL_PREFIXES 把 gemini-nano-banana-* 送进
//     OpenAI 兼容的 /v1/images/* 转发；
//   - group 31：gemini 平台账号，模型映射里也列了 gemini-nano-banana-3（中转站把
//     它挂到了 Gemini 账号上）。
func newNanoBananaRouteFixture() (*GatewayService, *APIKey, int64, int64) {
	openaiID := int64(21)
	geminiID := int64(31)
	svc := &GatewayService{
		accountRepo: &modelsListAccountRepoStub{
			byGroup: map[int64][]Account{
				openaiID: {{
					ID:       1001,
					Platform: PlatformOpenAI,
					Type:     AccountTypeAPIKey,
				}},
				geminiID: {{
					ID:       1002,
					Platform: PlatformGemini,
					Credentials: map[string]any{
						"model_mapping": map[string]any{
							"gemini-nano-banana-3": "gemini-nano-banana-3",
						},
					},
				}},
			},
		},
	}
	key := &APIKey{
		GroupID:       &openaiID,
		Group:         &Group{ID: openaiID, Platform: PlatformOpenAI, Status: StatusActive},
		RouteGroupIDs: []int64{openaiID, geminiID},
	}
	return svc, key, openaiID, geminiID
}

// 根因：不限平台时，gemini 分组账号目录里列了同名模型，就把请求解析成 gemini；
// 而 /v1/images/* 只有 OpenAI/Grok 生图 handler，路由层于是直接回
// 404 {"error":{"message":"Images API is not supported for this platform", ...}}（94 字节）。
func TestUpstreamPlatformForModel_SmartRouteKeyGeminiCatalogStealsNanoBananaWithoutScope(t *testing.T) {
	svc, key, _, _ := newNanoBananaRouteFixture()

	platform, ok := svc.UpstreamPlatformForModel(context.Background(), key, "gemini-nano-banana-3")
	require.True(t, ok)
	require.Equal(t, PlatformGemini, platform,
		"without a dispatch scope the gemini account catalog wins over the openai image group")
}

// 修复后：/v1/images/* 的解析范围收在 OpenAI/Grok，同名模型不会再被 gemini 分组抢走。
func TestUpstreamPlatformForModel_SmartRouteKeyScopedToImagesResolvesOpenAI(t *testing.T) {
	svc, key, _, _ := newNanoBananaRouteFixture()

	ctx := WithDispatchPlatformScope(context.Background(), PlatformOpenAI, PlatformGrok)
	platform, ok := svc.UpstreamPlatformForModel(ctx, key, "gemini-nano-banana-3")
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, platform)
}

// 入口组目录未知、旁组目录非空时，未命中目录的模型（Qwen-image-3.0-2K）原本返回
// 「未解析」，只能靠入口组平台兜底；限了范围后应稳定解析到 openai。
func TestUpstreamPlatformForModel_SmartRouteKeyScopedToImagesResolvesOpenAIForUnknownModel(t *testing.T) {
	svc, key, _, _ := newNanoBananaRouteFixture()

	if _, ok := svc.UpstreamPlatformForModel(context.Background(), key, "Qwen-image-3.0-2K"); ok {
		t.Log("unscoped resolution answered for an unlisted model; scope still has to pin it to openai")
	}

	ctx := WithDispatchPlatformScope(context.Background(), PlatformOpenAI, PlatformGrok)
	platform, ok := svc.UpstreamPlatformForModel(ctx, key, "Qwen-image-3.0-2K")
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, platform)
}

// 范围只约束本次请求：不带范围时其它端点照旧按账号目录/模型名解析（gemini 模型的
// gemini 分组仍然胜出），避免修复把 /v1beta 的既有行为带歪。
func TestDispatchPlatformScopeDoesNotLeakAcrossRequests(t *testing.T) {
	svc, key, _, _ := newNanoBananaRouteFixture()

	scopedCtx := WithDispatchPlatformScope(context.Background(), PlatformOpenAI, PlatformGrok)
	platform, ok := svc.UpstreamPlatformForModel(scopedCtx, key, "gemini-nano-banana-3")
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, platform)

	platform, ok = svc.UpstreamPlatformForModel(context.Background(), key, "gemini-nano-banana-3")
	require.True(t, ok)
	require.Equal(t, PlatformGemini, platform)

	require.Nil(t, DispatchPlatformScopeFromContext(context.Background()))
	require.Equal(t, []string{PlatformGrok, PlatformOpenAI}, DispatchPlatformScopeFromContext(scopedCtx))
}

// 单分组 Key 不受影响：没有别的分组可选时，openai 分组的 passthrough 结果不变。
func TestUpstreamPlatformForModel_SingleGroupKeyWithImagesScopeKeepsOpenAI(t *testing.T) {
	openaiID := int64(21)
	svc := &GatewayService{
		accountRepo: &modelsListAccountRepoStub{
			byGroup: map[int64][]Account{
				openaiID: {{
					ID:       1001,
					Platform: PlatformOpenAI,
					Type:     AccountTypeAPIKey,
				}},
			},
		},
	}
	key := &APIKey{
		GroupID: &openaiID,
		Group:   &Group{ID: openaiID, Platform: PlatformOpenAI, Status: StatusActive},
	}
	platform, ok := svc.UpstreamPlatformForModel(
		WithDispatchPlatformScope(context.Background(), PlatformOpenAI, PlatformGrok),
		key, "gemini-nano-banana-3")
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, platform)
}
