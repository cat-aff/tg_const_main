package giveaways

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// The original Debian Canvas image resolves Arial to DejaVu Sans.
// Keep a Cyrillic-capable fallback for development machines without it.
func typeface(name string, fallback []byte) (*opentype.Font, error) {
	data, err := os.ReadFile(filepath.Join("/usr/share/fonts/truetype/dejavu", name+".ttf"))
	if err != nil {
		data = fallback
	}
	return opentype.Parse(data)
}

func (v *renderer) loadFaces() error {
	for _, style := range []struct {
		name     string
		fallback []byte
		sizes    []int
	}{
		{"DejaVuSans", goregular.TTF, []int{30, 32, 38}},
		{"DejaVuSans-Bold", gobold.TTF, []int{40, 48, 55, 56}},
	} {
		parsed, err := typeface(style.name, style.fallback)
		if err != nil {
			return err
		}
		for _, size := range style.sizes {
			face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: float64(size), DPI: 72})
			if err != nil {
				return err
			}
			v.faces[size] = face
		}
	}
	return nil
}

func (v *renderer) close() {
	for _, f := range v.faces {
		f.Close()
	}
}

func (v *renderer) label(dst draw.Image, text string, size, baseline int, c color.Color, shadow bool) {
	if text == "" {
		return
	}
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: v.faces[size]}
	d.Dot = fixed.Point26_6{X: (fixed.I(width) - d.MeasureString(text)) / 2, Y: fixed.I(baseline)}
	if shadow {
		bounds := dst.Bounds().Intersect(image.Rect(0, baseline-size-10, width, baseline+size/2))
		mask := image.NewAlpha(bounds)
		glyph := d
		glyph.Dst = mask
		glyph.Src = image.White
		glyph.DrawString(text)
		blur(mask, 2)
		draw.DrawMask(dst, bounds, image.NewUniform(color.RGBA{A: 128}), image.Point{}, mask, bounds.Min, draw.Over)
	}
	d.DrawString(text)
}

// Three box passes approximate the original Canvas shadow on the alpha mask.
func blur(mask *image.Alpha, r int) {
	tmp := image.NewAlpha(mask.Bounds())
	line := func(dst, src []byte, start, stride, n int) {
		sum := 0
		for i := -r; i < n; i++ {
			if i+r < n {
				sum += int(src[start+(i+r)*stride])
			}
			if i > r {
				sum -= int(src[start+(i-r-1)*stride])
			}
			if i >= 0 {
				dst[start+i*stride] = uint8(sum / (2*r + 1))
			}
		}
	}
	for range 3 {
		for y := range mask.Rect.Dy() {
			line(tmp.Pix, mask.Pix, y*mask.Stride, 1, mask.Rect.Dx())
		}
		for x := range mask.Rect.Dx() {
			line(mask.Pix, tmp.Pix, x, mask.Stride, mask.Rect.Dy())
		}
	}
}

func overlay(dst draw.Image, area image.Rectangle, c color.Color) {
	draw.Draw(dst, area, image.NewUniform(c), image.Point{}, draw.Over)
}

// Interpolate to the floored dark endpoint, as in darkenColor in Canvas.
func gradient(dst *image.RGBA, base color.RGBA, factor float64, diagonal bool) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	if !diagonal {
		w = 0
	}
	denom := float64(w*w + h*h)
	end := func(c uint8) float64 { return math.Floor(float64(c)*factor) - float64(c) }
	dr, dg, db := end(base.R), end(base.G), end(base.B)
	for y := range h {
		row := dst.Pix[y*dst.Stride:]
		for x := range dst.Rect.Dx() {
			t := (float64(x*w+y*h) + float64(w+h)/2) / denom
			row[0], row[1], row[2], row[3] = uint8(float64(base.R)+dr*t+.5), uint8(float64(base.G)+dg*t+.5), uint8(float64(base.B)+db*t+.5), 255
			row = row[4:]
		}
	}
}

func roundedMask(rect image.Rectangle, r float32) *image.Alpha {
	mask := image.NewAlpha(rect)
	w, h := float32(rect.Dx()), float32(rect.Dy())
	z := vector.NewRasterizer(rect.Dx(), rect.Dy())
	z.MoveTo(r, 0)
	z.LineTo(w-r, 0)
	z.QuadTo(w, 0, w, r)
	z.LineTo(w, h-r)
	z.QuadTo(w, h, w-r, h)
	z.LineTo(r, h)
	z.QuadTo(0, h, 0, h-r)
	z.LineTo(0, r)
	z.QuadTo(0, 0, r, 0)
	z.ClosePath()
	z.Draw(mask, rect, image.White, image.Point{})
	return mask
}

func framed(dst draw.Image, src image.Image, rect image.Rectangle, radius, border int) {
	outer := rect.Inset(-border)
	inner := rect.Inset(border - 1)
	radius = min(radius, rect.Dx()/2, rect.Dy()/2)
	outline := roundedMask(outer, float32(radius+border))
	if !inner.Empty() {
		inside := roundedMask(inner, float32(max(0, radius-border+1)))
		// Leave transparent parts of a prize image open to the card gradient.
		for y := inner.Min.Y; y < inner.Max.Y; y++ {
			line := outline.Pix[outline.PixOffset(inner.Min.X, y):]
			mask := inside.Pix[inside.PixOffset(inner.Min.X, y):]
			for i := range inner.Dx() {
				line[i] = min(line[i], 255-mask[i])
			}
		}
		draw.DrawMask(dst, inner, src, inner.Min, inside, inner.Min, draw.Over)
	}
	draw.DrawMask(dst, outer, image.White, image.Point{}, outline, outer.Min, draw.Over)
}

func polygon(dst draw.Image, c color.Color, points ...[2]float64) {
	var box image.Rectangle
	for _, p := range points {
		x, y := int(math.Floor(p[0])), int(math.Floor(p[1]))
		box = box.Union(image.Rect(x, y, x+2, y+2))
	}
	z := vector.NewRasterizer(box.Dx(), box.Dy())
	for i, p := range points {
		x, y := float32(p[0])-float32(box.Min.X), float32(p[1])-float32(box.Min.Y)
		if i == 0 {
			z.MoveTo(x, y)
		} else {
			z.LineTo(x, y)
		}
	}
	z.ClosePath()
	z.Draw(dst, box, image.NewUniform(c), image.Point{})
}
