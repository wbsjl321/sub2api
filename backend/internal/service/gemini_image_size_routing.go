package service

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// AccountExtraGeminiImageSizeTiers 是账号允许承接的原生 Gemini 生图尺寸档位列表
// （1K/2K/4K/8K）。缺省或空列表表示不限；配置后只放行列表内的档位，
// 供 /v1beta 生图按 imageConfig.imageSize 分流到不同上游账号。
const AccountExtraGeminiImageSizeTiers = "gemini_image_size_tiers"

var geminiImageSizeTierPattern = regexp.MustCompile(`(?i)"image_?size"\s*:\s*"([^"]+)"`)

type geminiImageSizeTierCtxKey struct{}

// WithGeminiImageSizeTier 记录本次 Gemini 原生生图请求的尺寸档位，选号时据此过滤账号。
func WithGeminiImageSizeTier(ctx context.Context, tier string) context.Context {
	tier = strings.ToUpper(strings.TrimSpace(tier))
	if tier == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, geminiImageSizeTierCtxKey{}, tier)
}

func geminiImageSizeTierFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	tier, ok := ctx.Value(geminiImageSizeTierCtxKey{}).(string)
	return tier, ok && tier != ""
}

// ExtractGeminiImageSizeTier 从 Gemini 原生请求体中提取 imageConfig.imageSize 档位。
// 识别 1K/2K/4K/8K，未指定或不认识时返回空串。
func ExtractGeminiImageSizeTier(body []byte) string {
	m := geminiImageSizeTierPattern.FindSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	tier := strings.ToUpper(strings.TrimSpace(string(m[1])))
	switch tier {
	case "1K", "2K", "4K", "8K":
		return tier
	}
	return ""
}

// GeminiImageSizeTiers 返回账号限定的原生生图尺寸档位；未配置时返回 nil（不限）。
func (a *Account) GeminiImageSizeTiers() []string {
	if a == nil || a.Extra == nil {
		return nil
	}
	var rawValues []string
	switch raw := a.Extra[AccountExtraGeminiImageSizeTiers].(type) {
	case []any:
		for _, item := range raw {
			if value, ok := item.(string); ok {
				rawValues = append(rawValues, value)
			}
		}
	case []string:
		rawValues = raw
	}
	tiers := make([]string, 0, len(rawValues))
	for _, value := range rawValues {
		normalized := strings.ToUpper(strings.TrimSpace(value))
		if normalized != "" && !slices.Contains(tiers, normalized) {
			tiers = append(tiers, normalized)
		}
	}
	if len(tiers) == 0 {
		return nil
	}
	return tiers
}

// SupportsGeminiImageSizeTier 报告账号是否允许承接该尺寸档位。
func (a *Account) SupportsGeminiImageSizeTier(tier string) bool {
	tiers := a.GeminiImageSizeTiers()
	return tiers == nil || slices.Contains(tiers, strings.ToUpper(strings.TrimSpace(tier)))
}

func geminiImageSizeVetoReason(ctx context.Context, account *Account) (bool, string) {
	tier, ok := geminiImageSizeTierFromContext(ctx)
	if !ok || account == nil {
		return false, ""
	}
	if !account.SupportsGeminiImageSizeTier(tier) {
		return true, "gemini_image_size_tier_unsupported"
	}
	return false, ""
}

// GeminiImageSizeExcludedAccountIDs 返回分组内不允许承接该 Gemini 原生尺寸档位的账号 ID。
// 用于在请求入口把这些账号加入选号排除集，覆盖粘性会话等不会携带完整 Extra 的快捷选号路径。
func (s *GatewayService) GeminiImageSizeExcludedAccountIDs(ctx context.Context, groupID *int64, requestedModel, tier string) map[int64]struct{} {
	tier = strings.ToUpper(strings.TrimSpace(tier))
	if s == nil || groupID == nil || tier == "" {
		return nil
	}
	group := s.schedulingGroupForRequest(ctx, groupID)
	platform, hasForcePlatform, err := s.resolvePlatform(ctx, groupID, group, requestedModel)
	if err != nil {
		return nil
	}
	accounts, _, err := s.listSchedulableAccountPtrs(ctx, groupID, platform, hasForcePlatform)
	if err != nil {
		return nil
	}
	var excluded map[int64]struct{}
	var dbgTiers []string
	for _, acc := range accounts {
		if acc == nil {
			continue
		}
		dbgTiers = append(dbgTiers, fmt.Sprintf("%d:%v", acc.ID, acc.GeminiImageSizeTiers()))
		if !acc.SupportsGeminiImageSizeTier(tier) {
			if excluded == nil {
				excluded = make(map[int64]struct{})
			}
			excluded[acc.ID] = struct{}{}
		}
	}
	slog.Info("gemini.image_size_excluded_helper", "tier", tier, "platform", platform, "accounts", dbgTiers, "excluded", excluded)
	return excluded
}
