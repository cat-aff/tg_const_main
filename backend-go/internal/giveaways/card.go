package giveaways

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	xdraw "golang.org/x/image/draw"
)

// Canvas applies globalAlpha to each drawing operation. Fade the foreground
// independently so the text and prize stay visible while the card appears.
type winnerCard struct {
	panel, content *image.RGBA
}

func (v *renderer) card(p prize, w Person, place int, picture image.Image) winnerCard {
	area := image.Rect(108, 480, 972, 1440)
	panel := image.NewRGBA(area.Inset(-3))
	surface := image.NewRGBA(area)
	gradient(surface, v.palette["cardColor"], .8, true)
	framed(panel, surface, area, 30, 3)
	content := image.NewRGBA(area)
	showUsername := w.Username != "" && strings.TrimSpace(w.First+" "+w.Last) == ""
	const titleStep, idStep, userStep, projectStep = 48 + 70, 56 + 75, 38 + 50, 32 + 50
	total := titleStep + idStep
	if showUsername {
		total += userStep
	}
	if w.Project != "" {
		total += projectStep
	}
	var dx, dy int
	if picture != nil {
		w, h := picture.Bounds().Dx(), picture.Bounds().Dy()
		scale := min(1.0, float64(area.Dx())*.7/float64(w), 280.0/float64(h))
		dx, dy = max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale)))
		total += 20 + dy
	}
	y := (height - total) / 2
	line := func(text string, size, step int, fg color.Color) {
		v.label(content, text, size, y+v.faces[size].Metrics().Ascent.Ceil(), fg, false)
		y += step
	}
	title := p.Name
	if title == "" {
		title = "Победитель"
	}
	if place > 0 {
		title += fmt.Sprintf(" (%d место)", place)
	}
	line(title, 48, titleStep, color.White)
	line(fmt.Sprintf("ID: %d", w.User), 56, idStep, color.White)
	if showUsername {
		line("@"+w.Username, 38, userStep, parseColor("#e0e0e0"))
	}
	if w.Project != "" {
		line(w.Project, 32, projectStep, parseColor("#b0b0b0"))
	}
	if picture != nil {
		y += 20
		x := (width - dx) / 2
		rect := image.Rect(x, y, x+dx, y+dy)
		scaled := image.NewRGBA(rect)
		xdraw.BiLinear.Scale(scaled, rect, picture, picture.Bounds(), draw.Src, nil)
		framed(content, scaled, rect, 15, 2)
	}
	return winnerCard{panel, content}
}

func (v *renderer) reveal(card winnerCard, frame int) {
	copy(v.frame.Pix, v.background.Pix)
	for _, layer := range []*image.RGBA{card.panel, card.content} {
		b := layer.Bounds()
		if frame >= 15 {
			draw.Draw(v.frame, b, layer, b.Min, draw.Over)
			continue
		}
		scale := .8 + .2*float64(frame)/15
		dx, dy := int(math.Round(float64(b.Dx())*scale/2)), int(math.Round(float64(b.Dy())*scale/2))
		dest := image.Rect(540-dx, 960-dy, 540+dx, 960+dy)
		mask := image.NewUniform(color.Alpha{A: uint8(frame * 17)})
		xdraw.BiLinear.Scale(v.frame, dest, layer, b, draw.Over, &xdraw.Options{SrcMask: mask})
	}
	if frame > 9 {
		v.confetti(float64(frame)/fps - .3)
	}
}

var confettiColors = []color.RGBA{
	parseColor("#ff6b6b"), parseColor("#4ecdc4"), parseColor("#45b7d1"), parseColor("#f9ca24"),
	parseColor("#6c5ce7"), parseColor("#a29bfe"), parseColor("#fd79a8"), parseColor("#00b894"),
}

func (v *renderer) confetti(t float64) {
	for i := range 50 {
		seed := float64(i) * .1
		x := width * (.2 + .6*math.Mod(seed*7, 1))
		y := height * (.1 + .8*math.Mod(t*2+seed, 1))
		half := (10 + math.Mod(seed*5, 10)) / 2
		sin, cos := math.Sincos((t*5 + seed) * math.Pi)
		a, b := half*(cos-sin), half*(cos+sin)
		c := confettiColors[int(seed*float64(len(confettiColors)))%len(confettiColors)]
		polygon(v.frame, c, [2]float64{x - a, y - b}, [2]float64{x + b, y - a}, [2]float64{x + a, y + b}, [2]float64{x - b, y + a})
	}
}
