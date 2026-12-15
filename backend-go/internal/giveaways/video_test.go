package giveaways

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"testing"
)

func TestCanvasSpinDistance(t *testing.T) {
	for _, count := range []int{1, 2, 16, 150, maxParticipants} {
		for _, target := range []int{0, count - 1} {
			for frame := 0; frame <= spinFrames; frame++ {
				t0 := float64(frame) / fps / 3.5
				initial := float64(25*count) * .2
				distance := float64(12*count+target-1) - initial
				want := initial + (1-math.Pow(1-t0, 3))*distance + 1
				if math.Abs(slotPosition(target, count, frame)-want) > 1e-8 {
					t.Fatal(count, target, frame)
				}
			}
		}
	}
}

func TestWinnerDetailsAndTransparency(t *testing.T) {
	g := videoExample()
	v, err := newRenderer(t.TempDir(), &g)
	if err != nil {
		t.Fatal(err)
	}
	defer v.close()
	p := g.Prizes[0]
	w := *p.Winner
	w.First = "Мария"
	img := image.NewRGBA(image.Rect(0, 0, 320, 200))
	card := v.card(p, w, 1, img)
	w.Username = ""
	if !bytes.Equal(card.content.Pix, v.card(p, w, 1, img).content.Pix) {
		t.Fatal("username should be hidden when the winner has a name")
	}
	w.First = ""
	w.Username = "demo"
	named := v.card(p, w, 1, img)
	w.Username = ""
	if bytes.Equal(named.content.Pix, v.card(p, w, 1, img).content.Pix) {
		t.Fatal("missing username for unnamed winner")
	}
	// The center of a transparent prize must show the gradient through the photo.
	if card.content.RGBAAt(540, 1120).A != 0 {
		t.Fatal("opaque prize backing")
	}
	if card.panel.RGBAAt(110, 482).A != 0 {
		t.Fatal("white pixels outside rounded corner")
	}
	if card.panel.RGBAAt(200, 600) == card.panel.RGBAAt(870, 1300) {
		t.Fatal("flat panel")
	}
}

// Reference frames from backend/generateRouletteVideo.js in the original
// Debian / node-canvas image, area-downsampled 4:1. Compare only the area
// containing the animation, allowing small rasterizer and hinting variations.
func TestCanvasFrames(t *testing.T) {
	if _, err := os.Stat("/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"); os.IsNotExist(err) {
		t.Skip("requires fonts-dejavu-core")
	}
	names := []string{"Мария", "Олег", "Виктория", "Иван", "Владислав", "Екатерина", "Максим", "Кирилл", "София", "Полина", "Анна", "Сергей", "Ирина", "Юля", "Михаил", "Алина"}
	var g giveaway
	for i, name := range names {
		g.Participants = append(g.Participants, participant{Person: Person{User: 1230001 + int64(i), First: name, Username: fmt.Sprintf("sample_%d", i+1), Project: "Пример"}})
	}
	g.Participants[2].Last = "Коваль"
	v, err := newRenderer(t.TempDir(), &g)
	if err != nil {
		t.Fatal(err)
	}
	defer v.close()
	read := func(name string) image.Image {
		t.Helper()
		f, err := os.Open("testdata/" + name + ".png")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		im, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		return im
	}
	for _, n := range []int{41, 105, 184} {
		if n <= spinFrames {
			v.spin(2, n)
		} else {
			v.reveal(v.card(prize{Name: "Подарок"}, g.Participants[2].Person, 1, read("gift")), n-spinFrames-holdFrames)
		}
		ref := read(fmt.Sprintf("canvas-%d", n))
		var delta float64
		area := image.Rect(20, 115, 250, 365)
		for y := area.Min.Y; y < area.Max.Y; y++ {
			for x := area.Min.X; x < area.Max.X; x++ {
				var sums [3]int
				for dy := range 4 {
					for dx := range 4 {
						c := v.frame.RGBAAt(4*x+dx, 4*y+dy)
						sums[0] += int(c.R)
						sums[1] += int(c.G)
						sums[2] += int(c.B)
					}
				}
				r, g, b, _ := ref.At(x, y).RGBA()
				for i, c := range []uint32{r, g, b} {
					delta += math.Abs(float64(sums[i])/16 - float64(c>>8))
				}
			}
		}
		mean := delta / float64(3*area.Dx()*area.Dy())
		if mean > 2 {
			t.Errorf("frame %d differs from Canvas by %.3f levels per RGB channel", n, mean)
		}
	}
}
