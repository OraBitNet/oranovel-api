package imageproc

import (
	"image"
	"image/color"
)

// FitCover 中心裁剪到 width:height 比例后缩放到 width×height。
//
// 作品封面是固定的竖版比例：横图或方图按目标比例裁掉多余的两侧，不拉伸、
// 不补边。与 FitSquare 一致，源图裁剪区小于目标尺寸时不放大——把一张
// 200px 的图撑到 600px 只会得到一团糊。
func FitCover(src image.Image, width, height int) *image.NRGBA {
	if width <= 0 {
		width = 600
	}
	if height <= 0 {
		height = 800
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, width, height))
	}

	// 按目标比例取原图上最大的居中矩形：横图裁两侧，竖图裁上下。
	cropW, cropH := w, h
	if w*height > h*width {
		cropW = h * width / height
	} else {
		cropH = w * height / width
	}
	if cropW <= 0 {
		cropW = w
	}
	if cropH <= 0 {
		cropH = h
	}
	offX := bounds.Min.X + (w-cropW)/2
	offY := bounds.Min.Y + (h-cropH)/2
	rect := image.Rect(offX, offY, offX+cropW, offY+cropH)

	// 裁剪区比目标小时按同一比例缩小输出，保持比例不被拉变形。
	dstW, dstH := width, height
	if cropW < width {
		dstW = cropW
		dstH = cropW * height / width
		if dstH <= 0 {
			dstH = cropH
		}
	}
	return resample(src, rect, dstW, dstH)
}

// resample 把 src 的 rect 区域用盒式平均采样缩放到 dstW×dstH。
//
// 头像与封面共用这一段循环：两者只差裁剪矩形，采样质量与边界处理必须一致，
// 否则同一张图会因入口不同而出现两种缩略效果。
func resample(src image.Image, rect image.Rectangle, dstW, dstH int) *image.NRGBA {
	if dstW <= 0 || dstH <= 0 {
		return image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}
	sw, sh := rect.Dx(), rect.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		y0 := rect.Min.Y + y*sh/dstH
		y1 := rect.Min.Y + (y+1)*sh/dstH
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > rect.Max.Y {
			y1 = rect.Max.Y
		}
		for x := 0; x < dstW; x++ {
			x0 := rect.Min.X + x*sw/dstW
			x1 := rect.Min.X + (x+1)*sw/dstW
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > rect.Max.X {
				x1 = rect.Max.X
			}
			var rs, gs, bs, as uint64
			var n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, bl, a := src.At(sx, sy).RGBA()
					rs += uint64(r)
					gs += uint64(g)
					bs += uint64(bl)
					as += uint64(a)
					n++
				}
			}
			if n == 0 {
				continue
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rs / n >> 8),
				G: uint8(gs / n >> 8),
				B: uint8(bs / n >> 8),
				A: uint8(as / n >> 8),
			})
		}
	}
	return dst
}
