package imageproc

import (
	"image"
	"image/color"
	"testing"
)

func TestFitCoverProducesRequestedSize(t *testing.T) {
	out := FitCover(solid(1200, 1600), 600, 800)
	if got := out.Bounds().Dx(); got != 600 {
		t.Fatalf("宽 = %d, 期望 600", got)
	}
	if got := out.Bounds().Dy(); got != 800 {
		t.Fatalf("高 = %d, 期望 800", got)
	}
}

func TestFitCoverCropsLandscapeToPortrait(t *testing.T) {
	// 2400×800 横图取 3:4 只能留下中间 600px 宽的一段：左半红、右半蓝，
	// 裁完交界应当落在输出正中，两侧的红蓝都还在（说明是居中裁剪而非左对齐）。
	src := image.NewNRGBA(image.Rect(0, 0, 2400, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 2400; x++ {
			c := color.NRGBA{B: 255, A: 255}
			if x < 1200 {
				c = color.NRGBA{R: 255, A: 255}
			}
			src.SetNRGBA(x, y, c)
		}
	}
	out := FitCover(src, 600, 800)
	if out.Bounds().Dx() != 600 || out.Bounds().Dy() != 800 {
		t.Fatalf("尺寸 = %v, 期望 600×800", out.Bounds())
	}
	if px := out.NRGBAAt(2, 400); px.R <= px.B {
		t.Fatalf("左侧应保留红色, got %+v", px)
	}
	if px := out.NRGBAAt(597, 400); px.B <= px.R {
		t.Fatalf("右侧应保留蓝色, got %+v", px)
	}
	if px := out.NRGBAAt(299, 400); px.R <= px.B {
		t.Fatalf("交界前应是红色, got %+v", px)
	}
	if px := out.NRGBAAt(300, 400); px.B <= px.R {
		t.Fatalf("交界后应是蓝色, got %+v", px)
	}
}

func TestFitCoverDoesNotUpscale(t *testing.T) {
	out := FitCover(solid(150, 200), 600, 800)
	if got := out.Bounds().Dx(); got != 150 {
		t.Fatalf("宽 = %d, 期望保持 150（不放大）", got)
	}
	if got := out.Bounds().Dy(); got != 200 {
		t.Fatalf("高 = %d, 期望保持 200（比例不破）", got)
	}
}

func TestFitCoverFallsBackToDefaults(t *testing.T) {
	out := FitCover(solid(1200, 1600), 0, 0)
	if got := out.Bounds().Dx(); got != 600 {
		t.Fatalf("宽 = %d, 期望回落 600", got)
	}
	if got := out.Bounds().Dy(); got != 800 {
		t.Fatalf("高 = %d, 期望回落 800", got)
	}
}
