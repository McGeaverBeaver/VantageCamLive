package weather

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/vector"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

var alertBG = map[string]color.NRGBA{
	"red":    {220, 38, 38, 255},
	"orange": {255, 120, 0, 255},
	"yellow": {255, 215, 0, 255},
	"grey":   {107, 114, 128, 255},
}

// rect fills like Pillow's rectangle([(x0,y0),(x1,y1)]): both corners
// inclusive, replacing the pixels.
func rect(img draw.Image, x0, y0, x1, y1 int, c color.Color) {
	render.Set(img, image.Rect(x0, y0, x1+1, y1+1).Intersect(img.Bounds()), c)
}

// watchBorder is the dashed outline that marks a WATCH.
func watchBorder(img draw.Image, x0, y0, w, h int, c color.Color) {
	const dash, gap = 15, 10
	hline := func(x, y int) { rect(img, x, y-1, min(x+dash, x0+w), y+1, c) }
	vline := func(x, y int) { rect(img, x-1, y, x+1, min(y+dash, y0+h), c) }
	for x := x0; x < x0+w; x += dash + gap {
		hline(x, y0+2)
		hline(x, y0+h-3)
	}
	for y := y0; y < y0+h; y += dash + gap {
		vline(x0+2, y)
		vline(x0+w-3, y)
	}
}

// warningSign draws the ⚠ glyph, or a vector triangle when the font lacks it.
func warningSign(img draw.Image, size float64, x, y float64, c color.Color) {
	if render.HasGlyph(size, '⚠') {
		render.Text(img, render.Face(size), x, y, "⚠", c)
		return
	}
	s := float32(size)
	top := float32(y) + s*0.1
	r := vector.NewRasterizer(img.Bounds().Dx(), img.Bounds().Dy())
	r.MoveTo(float32(x)+s/2, top)
	r.LineTo(float32(x)+s, top+s*0.85)
	r.LineTo(float32(x), top+s*0.85)
	r.ClosePath()
	r.Draw(img, img.Bounds(), image.NewUniform(c), image.Point{})
	f := render.Face(size * 0.55)
	render.Text(img, f, x+float64(s)/2-render.Width(f, "!")/2, float64(top)+size*0.25, "!", contrast(c))
}

func contrast(c color.Color) color.Color {
	r, g, b, _ := c.RGBA()
	if r+g+b > 3*0x8000 {
		return black
	}
	return white
}

func inkWidth(f font.Face, s string) float64 {
	x0, _, x1, _ := render.InkBox(f, s)
	return x1 - x0
}

// shrink returns the largest size <= start (step 2) at which s fits maxW.
func shrink(s string, maxW float64, start, floor int) (font.Face, int) {
	size := start
	f := render.Face(float64(size))
	for render.Width(f, s) > maxW && size > floor {
		size -= 2
		f = render.Face(float64(size))
	}
	return f, size
}

var (
	reTags    = regexp.MustCompile(`<[^>]+>`)
	reClock   = regexp.MustCompile(`(?i)(\d{1,2}:\d{2}\s*(?:AM|PM)?)`)
	redFlashW = color.NRGBA{80, 15, 15, 255}
)

// drawAlert draws one alert row and reports whether it should flash (a red
// WARNING).
func drawAlert(img draw.Image, a Alert, y, w, rowH int, flashOff, showRegion bool) bool {
	bg, ok := alertBG[a.Color]
	if !ok {
		bg = alertBG["orange"]
	}
	text := color.Color(white)
	if a.Color == "yellow" || a.Color == "orange" {
		text = black
	}
	border := color.Color(black)
	if a.Color == "red" {
		border = white
	}
	flash := a.Type == "WARNING" && a.Color == "red"
	if flash && flashOff {
		bg = redFlashW
	}
	warning, region := a.Title, ""
	if i := strings.Index(a.Title, ","); i >= 0 {
		warning, region = strings.TrimSpace(a.Title[:i]), strings.TrimSpace(a.Title[i+1:])
	}
	rect(img, 0, y, w, y+rowH, bg)
	if a.Type == "WATCH" {
		watchBorder(img, 0, y, w, rowH, border)
	}
	issued := strings.TrimSpace(reTags.ReplaceAllString(a.Issued, ""))

	if rowH < 100 { // compact (stacked) layout
		warningSign(img, 35, 15, float64(y+(rowH-35)/2), text)
		f, size := shrink(warning, float64(w-200), 32, 18)
		wx := max(60, (w-int(inkWidth(f, warning)))/2)
		render.Text(img, f, float64(wx), float64(y+(rowH-size)/2), warning, text)
		if m := reClock.FindStringSubmatch(issued); m != nil {
			ts := render.Face(18)
			render.Text(img, ts, float64(w)-inkWidth(ts, m[1])-15, float64(y+(rowH-18)/2), m[1], text)
		}
		return flash
	}
	warningSign(img, 55, 25, float64(y+45), text)
	if showRegion && region != "" {
		f := render.Face(24)
		render.Text(img, f, max(90, 490-inkWidth(f, region)/2), float64(y+10), region, text)
	}
	maxW := float64(w - 110)
	f, _ := shrink(warning, maxW, 55, 20)
	wy := 35
	if showRegion && region != "" {
		wy = 45
	}
	render.Text(img, f, max(90, 490-inkWidth(f, warning)/2), float64(y+wy), warning, text)
	if issued != "" {
		ts, _ := shrink(issued, maxW, 24, 14)
		render.Text(img, ts, max(90, 490-inkWidth(ts, issued)/2), float64(y+110), issued, text)
	}
	return flash
}

// AlertLayer draws the alert banner(s): one alert fills the band, several
// stack under a shared region header (at most three). Returns the image,
// whether any alert flashes, and whether a single STATEMENT uses half height.
func AlertLayer(alerts []Alert, w, h int, flashOff bool) (img *image.NRGBA, flash, statement bool) {
	img = render.New(w, h, nil)
	if len(alerts) == 0 {
		return img, false, false
	}
	if len(alerts) == 1 {
		a := alerts[0]
		statement = a.Type == "STATEMENT"
		content := h
		if statement {
			content = h / 2
		}
		return img, drawAlert(img, a, 0, w, content, flashOff, true), statement
	}
	const header = 30
	region := ""
	if i := strings.Index(alerts[0].Title, ","); i >= 0 {
		region = strings.TrimSpace(alerts[0].Title[i+1:])
	}
	rect(img, 0, 0, w, header, color.NRGBA{30, 30, 30, 220})
	if region != "" {
		f := render.Face(22)
		render.Text(img, f, float64((w-int(inkWidth(f, region)))/2), 4, region, white)
	}
	n := min(len(alerts), 3)
	row := (h - header) / n
	for i, a := range alerts[:n] {
		if drawAlert(img, a, header+i*row, w, row, flashOff, false) {
			flash = true
		}
	}
	return img, flash, false
}

// Combined is one refresh of the bottom-right overlay.
type Combined struct {
	Normal     image.Image
	Flash      image.Image // nil unless a red warning flashes
	Height     int
	AlertH     int
	NeedsFlash bool
	Statement  bool
}

// Combine fetches weather and alerts and lays them out (900 x 500: a
// 150-pixel alert band above the 350-pixel card). ok is false when both
// fetches failed - keep the previous overlay then.
func (s *Service) Combine(ctx context.Context) (Combined, bool) {
	const w, weatherH, alertH = 900, 350, 150
	total := weatherH + alertH
	alerts := s.Alerts(ctx)
	card := s.Card(ctx, w, weatherH)
	if card == nil && len(alerts) == 0 {
		s.logf("[Combined] Weather fetch failed and no alerts - keeping previous overlay")
		return Combined{}, false
	}
	// Both frames come from the same alert data, so a failed second fetch
	// can never blink the banner out during the flash cycle.
	on, flash, statement := AlertLayer(alerts, w, alertH, false)
	out := render.New(w, total, nil)
	weatherY := alertH
	if statement {
		// Anchor to the bottom (the overlay is bottom-right aligned) so the
		// compact statement leaves no floating gap.
		content := alertH / 2
		weatherY = total - weatherH
		render.PastePIL(out, on.SubImage(image.Rect(0, 0, w, content)), 0, weatherY-content)
	} else {
		render.PastePIL(out, on, 0, 0)
	}
	if card != nil {
		render.PastePIL(out, card, 0, weatherY)
	}
	c := Combined{Normal: out, Height: total, AlertH: alertH, NeedsFlash: flash, Statement: statement}
	if flash {
		off, _, _ := AlertLayer(alerts, w, alertH, true)
		fo := render.New(w, total, nil)
		render.PastePIL(fo, off, 0, 0)
		if card != nil {
			render.PastePIL(fo, card, 0, alertH)
		}
		c.Flash = fo
	}
	return c, true
}

// Meta is the weather_combined_meta.txt text.
func (c Combined) Meta() string {
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	return fmt.Sprintf("height=%d\nalert_height=%d\nneeds_flash=%d\nis_statement=%d\n", c.Height, c.AlertH, b(c.NeedsFlash), b(c.Statement))
}

// Fallback draws the built-in "We'll Be Right Back" card (the safety net
// when the scene renderer is unavailable).
func (s *Service) Fallback(path string, w, h int, message string) error {
	if message == "" {
		message = "We'll Be Right Back"
	}
	img := render.New(w, h, color.NRGBA{20, 20, 30, 255})
	half := h / 2
	for i := 0; i < half; i++ {
		a := int(30 * (1 - float64(i)/float64(half)))
		c := color.NRGBA{uint8(20 - a/2), uint8(20 - a/2), uint8(30 - a/2), 255}
		rect(img, 0, i, w, i+1, c)
		rect(img, 0, h-i-1, w, h-i, c)
	}
	large, small := render.Face(120), render.Face(48)
	x0, y0, x1, y1 := render.InkBox(large, message)
	tw, th := x1-x0, y1-y0
	x := float64(int(float64(w)-tw) / 2)
	y := float64(int(float64(h)-th)/2 - 50)
	render.Text(img, large, x+4, y+4, message, black)
	render.Text(img, large, x, y, message, white)
	sub := "Experiencing technical difficulties - stream will resume shortly"
	render.Text(img, small, float64(int(float64(w)-inkWidth(small, sub))/2)+2, y+th+62, sub, black)
	render.Text(img, small, float64(int(float64(w)-inkWidth(small, sub))/2), y+th+60, sub, color.NRGBA{180, 180, 180, 255})
	if s.Cfg.Location != "" {
		render.Text(img, small, float64(int(float64(w)-inkWidth(small, s.Cfg.Location))/2), y-100, s.Cfg.Location, color.NRGBA{100, 150, 255, 255})
	}
	stamp := s.now().Format("2006-01-02 15:04:05")
	render.Text(img, small, float64(w)-inkWidth(small, stamp)-40, float64(h-80), stamp, color.NRGBA{100, 100, 100, 255})
	return render.SavePNG(path, img)
}

// DownloadIcons fetches the basmilius weather icon set once (skipped when
// the folder already holds icons). Bounded so it can never hold up a boot.
func (s *Service) DownloadIcons(ctx context.Context) error {
	if err := os.MkdirAll(s.IconDir, 0o755); err != nil {
		return err
	}
	if entries, _ := os.ReadDir(s.IconDir); len(entries) > 5 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	var items []struct {
		Name        string `json:"name"`
		Type        string `json:"type"`
		DownloadURL string `json:"download_url"`
	}
	if err := s.getJSON(ctx, "https://api.github.com/repos/basmilius/weather-icons/contents/production/fill/png/512", &items); err != nil {
		return err
	}
	for _, it := range items {
		if it.Type != "file" || !strings.HasSuffix(it.Name, ".png") || strings.ContainsAny(it.Name, `/\`) {
			continue
		}
		if err := s.download(ctx, it.DownloadURL, s.IconDir+string(os.PathSeparator)+it.Name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) download(ctx context.Context, u, path string) error {
	req, err := newGet(ctx, u)
	if err != nil {
		return err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := readAllLimit(resp.Body, 10<<20)
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(path, data)
}
