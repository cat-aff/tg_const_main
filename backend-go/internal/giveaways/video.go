package giveaways

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	width        = 1080
	height       = 1920
	fps          = 30
	spinFrames   = 105
	holdFrames   = 45
	revealFrames = 75
)

type renderer struct {
	background, frame *image.RGBA
	palette           map[string]color.Color
	faces             map[int]font.Face
	participants      []participant
	uploads           string
}

func parseColor(hex string) color.RGBA {
	n, _ := strconv.ParseUint(hex[1:], 16, 24)
	return color.RGBA{uint8(n >> 16), uint8(n >> 8), uint8(n), 255}
}

func newRenderer(dir string, g *giveaway) (*renderer, error) {
	parsed, err := opentype.Parse(gobold.TTF)
	if err != nil {
		return nil, err
	}
	bounds := image.Rect(0, 0, width, height)
	v := &renderer{background: image.NewRGBA(bounds), frame: image.NewRGBA(bounds), palette: map[string]color.Color{}, faces: map[int]font.Face{}, participants: g.Participants, uploads: dir}
	for _, size := range []int{30, 40, 48, 55} {
		face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: float64(size), DPI: 72})
		if err != nil {
			return nil, err
		}
		v.faces[size] = face
	}
	for key, fallback := range defaults {
		raw := g.Palette[key]
		if !colors.MatchString(raw) {
			raw = fallback
		}
		v.palette[key] = parseColor(raw)
	}
	if bg := readImage(dir, "giveaway_backgrounds", g.Background); bg != nil {
		w, h := bg.Bounds().Dx(), bg.Bounds().Dy()
		scale := max(float64(width)/float64(w), float64(height)/float64(h))
		x := (width - int(math.Ceil(float64(w)*scale))) / 2
		y := (height - int(math.Ceil(float64(h)*scale))) / 2
		xdraw.BiLinear.Scale(v.background, image.Rect(x, y, width-x, height-y), bg, bg.Bounds(), draw.Src, nil)
		draw.Draw(v.background, bounds, image.NewUniform(color.RGBA{0, 0, 0, 85}), image.Point{}, draw.Over)
	} else {
		fill(v.background, bounds, v.palette["backgroundColor"])
	}
	return v, nil
}

func fill(dst draw.Image, area image.Rectangle, c color.Color) {
	draw.Draw(dst, area, image.NewUniform(c), image.Point{}, draw.Src)
}
func (v *renderer) label(target draw.Image, text string, size, y int, c color.Color) {
	face := v.faces[size]
	d := font.Drawer{Dst: target, Src: image.NewUniform(c), Face: face}
	textRunes := []rune(text)
	if len(textRunes) > 80 {
		text = string(textRunes[:80])
	}
	if d.MeasureString(text).Ceil() > 790 {
		for len(textRunes) > 0 && d.MeasureString(text).Ceil() > 790 {
			textRunes = textRunes[:min(80, len(textRunes))-1]
			text = string(textRunes) + "…"
		}
	}
	d.Dot = fixed.P((width-d.MeasureString(text).Ceil())/2, y)
	d.DrawString(text)
}

// Modular indexing avoids allocating 25 copies of a large audience per frame.
func slotPosition(target, count, frame int) float64 {
	u := min(1.0, float64(frame)/spinFrames)
	return float64(target+count*7) - float64(min(count*7, 70))*math.Pow(1-u, 3)
}

func (v *renderer) spin(target, frame int) {
	copy(v.frame.Pix, v.background.Pix)
	fill(v.frame, image.Rect(88, 640, 992, 1280), color.RGBA{10, 10, 19, 255})
	slots := v.frame.SubImage(image.Rect(108, 660, 972, 1260)).(*image.RGBA)
	pos := slotPosition(target, len(v.participants), frame)
	center := int(math.Floor(pos))
	offset := int(math.Round((pos - float64(center)) * 200))
	for i := -1; i <= 2; i++ {
		p := v.participants[(center+i)%len(v.participants)]
		y := 860 + i*200 - offset
		bg := color.Color(color.RGBA{28, 29, 44, 255})
		fg := v.palette["participantColor"]
		size := 40
		if i == 0 && center%len(v.participants) == target && frame >= spinFrames-2 {
			bg, fg, size = v.palette["winnerColor"], v.palette["winnerTextColor"], 55
		}
		fill(slots, image.Rect(108, y, 972, y+200), color.White)
		fill(slots, image.Rect(110, y+2, 970, y+198), bg)
		name := p.name()
		v.label(slots, name, size, y+105, fg)
		sub := p.Project
		if p.Username != "" && name != "@"+p.Username {
			sub = "@" + p.Username
		}
		v.label(slots, sub, 30, y+155, fg)
	}
	for i := range 32 {
		fill(v.frame, image.Rect(540-i, 642+i, 541+i, 643+i), v.palette["winnerColor"])
		fill(v.frame, image.Rect(540-i, 1278-i, 541+i, 1279-i), v.palette["winnerColor"])
	}
}

func rounded(dst draw.Image, rect image.Rectangle, r int, c color.Color) {
	fill(dst, image.Rect(rect.Min.X, rect.Min.Y+r, rect.Max.X, rect.Max.Y-r), c)
	for i := range r {
		margin := r - int(math.Sqrt(float64(r*r-(r-i)*(r-i))))
		for _, y := range []int{rect.Min.Y + i, rect.Max.Y - i - 1} {
			fill(dst, image.Rect(rect.Min.X+margin, y, rect.Max.X-margin, y+1), c)
		}
	}
}

func (v *renderer) card(p prize, w Person, place int, picture image.Image) *image.RGBA {
	area := image.Rect(108, 480, 972, 1440)
	card := image.NewRGBA(area)
	rounded(card, area, 32, color.White)
	rounded(card, area.Inset(5), 27, v.palette["cardColor"])
	y := height/2 - 55
	if w.Username != "" {
		y -= 45
	}
	if w.Project != "" {
		y -= 45
	}
	if picture != nil {
		y -= 165
	}
	v.label(card, fmt.Sprintf("%s (%d место)", p.Name, place), 48, y, color.White)
	y += 120
	v.label(card, fmt.Sprintf("ID: %d", w.User), 55, y, color.White)
	if w.Username != "" {
		y += 90
		v.label(card, "@"+w.Username, 40, y, color.White)
	}
	if w.Project != "" {
		y += 90
		v.label(card, w.Project, 30, y, color.White)
	}
	if picture != nil {
		w, h := picture.Bounds().Dx(), picture.Bounds().Dy()
		scale := min(1.0, 600.0/float64(w), 280.0/float64(h))
		dx, dy := max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))
		x := (width - dx) / 2
		rect := image.Rect(x, y+60, x+dx, y+60+dy)
		fill(card, rect.Inset(-3), color.White)
		xdraw.BiLinear.Scale(card, rect, picture, picture.Bounds(), draw.Over, nil)
	}
	return card
}

func (v *renderer) reveal(card *image.RGBA, frame int) {
	copy(v.frame.Pix, v.background.Pix)
	if frame < 15 {
		scale := 0.8 + 0.2*float64(frame)/15
		dx, dy := int(432*scale), int(480*scale)
		dest := image.Rect(540-dx, 960-dy, 540+dx, 960+dy)
		mask := image.NewUniform(color.Alpha{A: uint8(frame * 17)})
		xdraw.BiLinear.Scale(v.frame, dest, card, card.Bounds(), draw.Over, &xdraw.Options{SrcMask: mask})
	} else {
		draw.Draw(v.frame, card.Bounds(), card, card.Bounds().Min, draw.Over)
	}
	if frame < 9 {
		return
	}
	for i := range 64 {
		age := frame - 9
		x := 100 + (i*137)%880 + int(math.Sin(float64(i*9+age)*.14)*42)
		y := 180 - (i*211)%650 + age*(15+i%13)
		c := []color.Color{v.palette["winnerColor"], color.White, color.RGBA{250, 92, 155, 255}}[i%3]
		fill(v.frame, image.Rect(x, y, x+8, y+16), c)
	}
}

// Stream raw frames to FFmpeg. Memory and temporary file count do not grow
// with animation length. One segment lasts 3.5 + 1.5 + 2.5 seconds.
func renderVideo(ctx context.Context, dir string, g *giveaway) (string, error) {
	executable, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", err
	}
	v, err := newRenderer(dir, g)
	if err != nil {
		return "", err
	}
	defer func() {
		for _, face := range v.faces {
			face.Close()
		}
	}()
	f, err := os.CreateTemp(dir, ".roulette-*.mp4")
	if err != nil {
		return "", err
	}
	f.Close()
	path := f.Name()
	keep := false
	defer func() {
		if !keep {
			os.Remove(path)
		}
	}()
	cmd := exec.CommandContext(ctx, executable, "-loglevel", "error", "-y", "-f", "rawvideo", "-pix_fmt", "rgba", "-s", "1080x1920", "-framerate", "30", "-i", "pipe:0", "-an", "-c:v", "libx264", "-threads", "2", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-movflags", "+faststart", path)
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		pipe.Close()
		return "", err
	}
	streamErr := v.frames(g, func() error { _, err := pipe.Write(v.frame.Pix); return err })
	pipe.Close()
	if err = cmd.Wait(); err != nil {
		return "", err
	}
	if streamErr != nil {
		return "", streamErr
	}
	keep = true
	return filepath.Base(path), nil
}
func (v *renderer) frames(g *giveaway, write func() error) error {
	index := map[int64]int{}
	for i, person := range v.participants {
		index[person.User] = i
	}
	for _, p := range g.Prizes {
		picture := readImage(v.uploads, "prize_images", p.Image)
		for i, w := range p.selected() {
			target, ok := index[w.User]
			if !ok {
				target = len(v.participants)
				v.participants = append(v.participants, participant{w, 1})
				index[w.User] = target
			}
			for frame := range spinFrames + holdFrames {
				if frame <= spinFrames {
					v.spin(target, frame)
				}
				if err := write(); err != nil {
					return err
				}
			}
			card := v.card(p, w, p.Start+i, picture)
			for frame := range revealFrames {
				v.reveal(card, frame)
				if err := write(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
