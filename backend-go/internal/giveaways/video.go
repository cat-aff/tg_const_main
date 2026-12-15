package giveaways

import (
	"context"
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
	palette           map[string]color.RGBA
	faces             map[int]font.Face
	participants      []participant
	uploads           string
}

func parseColor(hex string) color.RGBA {
	n, _ := strconv.ParseUint(hex[1:], 16, 24)
	return color.RGBA{uint8(n >> 16), uint8(n >> 8), uint8(n), 255}
}

func newRenderer(dir string, g *giveaway) (*renderer, error) {
	bounds := image.Rect(0, 0, width, height)
	v := &renderer{background: image.NewRGBA(bounds), frame: image.NewRGBA(bounds), palette: map[string]color.RGBA{}, faces: map[int]font.Face{}, uploads: dir}
	if err := v.loadFaces(); err != nil {
		v.close()
		return nil, err
	}
	v.participants = append([]participant(nil), g.Participants...)
	for i := range v.participants {
		v.participants[i].Person = v.participants[i].Person.display()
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
		draw.Draw(v.background, bounds, image.NewUniform(color.RGBA{0, 0, 0, 76}), image.Point{}, draw.Over)
	} else {
		gradient(v.background, v.palette["backgroundColor"], .9, false)
	}
	return v, nil
}

// The old animation started at the fifth copy of the list and stopped
// halfway through 25 copies. Work in slot coordinates without duplicating data.
func slotPosition(target, count, frame int) float64 {
	u := min(1.0, float64(frame)/spinFrames)
	start := 5*count + 1
	distance := 12*count + target - start
	return float64(start) + float64(distance)*(1-math.Pow(1-u, 3))
}

func (v *renderer) spin(target, frame int) {
	copy(v.frame.Pix, v.background.Pix)
	overlay(v.frame, image.Rect(88, 640, 992, 1280), color.RGBA{A: 178})
	slots := v.frame.SubImage(image.Rect(108, 660, 972, 1260)).(*image.RGBA)
	pos := slotPosition(target, len(v.participants), frame)
	center := int(math.Floor(pos))
	offset := int(math.Round((pos - float64(center)) * 200))
	for i := -1; i <= 2; i++ {
		index := (center + i) % len(v.participants)
		p := v.participants[index]
		y := 860 + i*200 - offset
		rect := image.Rect(108, y, 972, y+200)
		if !rect.Overlaps(slots.Bounds()) {
			continue
		}
		winner := i == 0 && index == target && frame*100 >= 85*spinFrames
		fg := v.palette["participantColor"]
		size := 40
		if winner {
			highlight := v.palette["winnerColor"]
			mask := image.NewAlpha(rect.Inset(-32))
			draw.Draw(mask, rect.Inset(-3), image.White, image.Point{}, draw.Src)
			draw.Draw(mask, rect.Inset(3), image.Transparent, image.Point{}, draw.Src)
			blur(mask, 10)
			draw.DrawMask(slots, mask.Rect, image.NewUniform(highlight), image.Point{}, mask, mask.Rect.Min, draw.Over)
			overlay(slots, rect.Inset(-3), highlight)
			fg, size = v.palette["winnerTextColor"], 55
		} else {
			alpha := uint8(13)
			if i == 0 && frame < spinFrames {
				alpha = 26
			}
			overlay(slots, rect, color.Alpha{A: alpha})
			for _, line := range []image.Rectangle{
				image.Rect(107, y-1, 973, y+1), image.Rect(107, y+199, 973, y+201),
				image.Rect(107, y, 109, y+200), image.Rect(971, y, 973, y+200),
			} {
				overlay(slots, line, color.White)
			}
		}
		name := p.name()
		v.label(slots, name, size, y+115, fg, winner)
		sub := p.Project
		if p.Username != "" && name != "@"+p.Username {
			sub = "@" + p.Username
		}
		v.label(slots, sub, 30, y+150, parseColor("#cccccc"), winner)
	}
	for _, sign := range []float64{-1, 1} {
		triangle := func(c color.Color, extra float64) {
			tip := 960 + sign*(315+extra)
			base := 960 + sign*(285-extra*.7)
			half := 30 + extra*1.7
			polygon(v.frame, c, [2]float64{540, tip}, [2]float64{540 - half, base}, [2]float64{540 + half, base})
		}
		triangle(color.Black, 2.1)
		triangle(v.palette["winnerColor"], -2.1)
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
	defer v.close()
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
	cmd := exec.CommandContext(ctx, executable, "-loglevel", "error", "-y", "-f", "rawvideo", "-pix_fmt", "rgba", "-s", "1080x1920", "-framerate", "30", "-i", "pipe:0", "-an", "-c:v", "libx264", "-threads", "2", "-preset", "fast", "-crf", "23", "-pix_fmt", "yuv420p", "-movflags", "+faststart", path)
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
			w = w.display()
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
