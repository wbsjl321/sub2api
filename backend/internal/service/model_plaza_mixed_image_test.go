package service

import (
	"context"
	"testing"
)

type mixedPlazaFixture map[string][]string

func (f mixedPlazaFixture) GetAvailableModels(_ context.Context, _ *int64, platform string) []string {
	return f[platform]
}
func TestModelPlazaMixedImageGroup(t *testing.T) {
	const pro = "gemini-3-pro-image-preview"
	s := &ModelPlazaService{listedModels: mixedPlazaFixture{PlatformOpenAI: {"nano-banana-pro"}, PlatformGemini: {"nano-banana-pro", pro, "gemini-3.1-flash-lite-image", "gemini-nano-banana-3", "gemini-nano-banana-2.1", "gemini-2.5-flash-image", "nano-banana-3", "gemini-2.5-pro", "*"}}}
	for _, enabled := range []bool{true, false} {
		g := &Group{ID: 21, Platform: PlatformOpenAI, AllowImageGeneration: enabled}
		pg := &PlazaGroup{}
		s.appendAccountListedModels(context.Background(), pg, g, nil, nil)
		want := 1
		if enabled {
			want = 6
		}
		if len(pg.Models) != want || pg.Models[0].Platform != PlatformOpenAI {
			t.Fatalf("unexpected models: %+v", pg.Models)
		}
		if enabled && (pg.Models[1].Name != pro || pg.Models[1].Platform != PlatformGemini) {
			t.Fatal("native Gemini image not listed")
		}
	}
}
