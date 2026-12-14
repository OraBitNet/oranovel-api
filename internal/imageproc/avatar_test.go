package imageproc

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

func solid(w, h int) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	return img
}

func TestFitSquareProducesRequestedSize(t *testing.T) {
	out := FitSquare(solid(400, 200), 64)
	if got := out.Bounds().Dx(); got != 64 {
		t.Fatalf("宽 = %d, 期望 64", got)
	}
	if got := out.Bounds().Dy(); got != 64 {
		t.Fatalf("高 = %d, 期望 64", got)
	}
}

func TestFitSquareDoesNotUpscale(t *testing.T) {
	out := FitSquare(solid(10, 10), 200)
	if got := out.Bounds().Dx(); got != 10 {
		t.Fatalf("宽 = %d, 期望保持 10（不放大）", got)
	}
}

func TestFitSquareCropsCenter(t *testing.T) {
	// 左半红、右半蓝的 2:1 图，裁中心正方形后应该蓝红交界落在正中。
	src := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			c := color.NRGBA{R: 255, A: 255}
			if x >= 100 {
				c = color.NRGBA{B: 255, A: 255}
			}
			src.SetNRGBA(x, y, c)
		}
	}
	out := FitSquare(src, 20)
	left, right := out.NRGBAAt(2, 10), out.NRGBAAt(17, 10)
	if left.R <= left.B {
		t.Fatalf("左侧应以红为主, got %+v", left)
	}
	if right.B <= right.R {
		t.Fatalf("右侧应以蓝为主, got %+v", right)
	}
}

func TestDecodeRejectsNonImage(t *testing.T) {
	if _, _, err := Decode(bytes.NewReader([]byte("not an image"))); err != ErrUnsupportedFormat {
		t.Fatalf("err = %v, 期望 ErrUnsupportedFormat", err)
	}
}

func TestDecodeRoundTripPNG(t *testing.T) {
	var buf bytes.Buffer
	if err := EncodePNG(&buf, solid(30, 30)); err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	img, format, err := Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if format != "png" {
		t.Fatalf("format = %q, 期望 png", format)
	}
	if img.Bounds().Dx() != 30 {
		t.Fatalf("宽 = %d, 期望 30", img.Bounds().Dx())
	}
}
