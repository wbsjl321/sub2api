package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGeminiTierProjectionRouting(t *testing.T) {
	for body, want := range map[string]string{
		`{"imageSize":"8K","generationConfig":{"imageConfig":{"imageSize":"1K"}}}`: "1K",
		`{"generation_config":{"image_config":{"image_size":" 8k "}}}`: "8K",
		`{"contents":[{"parts":[{"imageSize":"8K"}]}]}`: "",
		`{"generationConfig":{"imageConfig":{"imageSize":"16K"}}}`: "",
	} {
		if got := service.ExtractGeminiImageSizeTier([]byte(body)); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	low := service.Account{Extra: filterSchedulerExtra(map[string]any{service.AccountExtraGeminiImageSizeTiers: []any{"1K", "2K", "4K"}})}
	high := service.Account{Extra: filterSchedulerExtra(map[string]any{service.AccountExtraGeminiImageSizeTiers: []string{"8K"}})}
	for _, tier := range []string{"1K", "2K", "4K", "8K"} {
		if low.SupportsGeminiImageSizeTier(tier) != (tier != "8K") || high.SupportsGeminiImageSizeTier(tier) != (tier == "8K") {
			t.Fatal(tier)
		}
	}
}
