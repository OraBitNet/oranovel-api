// Package imageproc 提供头像所需的图像处理。
//
// 只用标准库：这里要的只是「中心裁成正方形 + 缩到固定边长」，盒式平均采样
// 在缩小时已经足够干净，比为一个函数拉进 golang.org/x/image 更划算，也让
// 关键路径的依赖保持为零。
//
// 标准库没有 WebP 解码器，webp 会以「无法解码」被拒；调用方据此报 400。
package imageproc

import (
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"

	// 注册解码器：Decode 只认得已注册的格式。
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
)

// ErrUnsupportedFormat 表示文件不是可解码的 PNG / JPEG / GIF。
var ErrUnsupportedFormat = errors.New("imageproc: unsupported format")

// ErrTooLarge 表示像素总量过大，解码会把内存吃光。
var ErrTooLarge = errors.New("imageproc: image too large")

// maxPixels 是允许解码的最大像素数（约 4000 万，4800×8000 以内）。
// 上传体积由设置里的图片上限把关，这里防的是「几 MB 的解压炸弹」。
const maxPixels = 40 << 20

// Decode 解码图片并返回格式名（jpeg / png / gif）。
//
// 参数要求 io.ReadSeeker：先读头部拿尺寸，再回到开头解全图。
// multipart.File 天然满足这个接口。
func Decode(r io.ReadSeeker) (image.Image, string, error) {
	cfg, format, err := image.DecodeConfig(r)
	if err != nil {
		return nil, "", ErrUnsupportedFormat
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxPixels {
		return nil, "", ErrTooLarge
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, "", ErrUnsupportedFormat
	}
	img, _, err := image.Decode(r)
	if err != nil {
		return nil, "", ErrUnsupportedFormat
	}
	return img, format, nil
}

// FitSquare 中心裁出最大正方形并缩放到 size×size。
//
// 原图短边小于 size 时不放大：把 20px 的图撑到 200px 只会得到一团糊。
func FitSquare(src image.Image, size int) *image.NRGBA {
	if size <= 0 {
		size = 200
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, size, size))
	}
	side := w
	if h < side {
		side = h
	}
	if side < size {
		size = side
	}
	offX := bounds.Min.X + (w-side)/2
	offY := bounds.Min.Y + (h-side)/2
	return resample(src, image.Rect(offX, offY, offX+side, offY+side), size, size)
}

// EncodeJPEG 以给定质量编码；质量越界时回落到 82。
func EncodeJPEG(dst io.Writer, img image.Image, quality int) error {
	if quality <= 0 || quality > 100 {
		quality = 82
	}
	return jpeg.Encode(dst, img, &jpeg.Options{Quality: quality})
}

// EncodePNG 无损编码：后台关掉「上传后压缩图片」时用，保住透明通道。
func EncodePNG(dst io.Writer, img image.Image) error {
	return png.Encode(dst, img)
}
