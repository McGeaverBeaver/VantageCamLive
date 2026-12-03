package lakefacts

import (
	"fmt"
	"image"
	"image/color"
	"strings"

	"golang.org/x/image/font"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Accents per category (header text and side bar).
var Accents = map[string]color.NRGBA{
	"history": {232, 184, 96, 255}, "nature": {110, 205, 120, 255}, "science": {110, 180, 245, 255},
	"funny": {250, 140, 190, 255}, "legends": {185, 150, 250, 255}, "people": {245, 160, 90, 255},
	"recent": {90, 215, 215, 255}, "quiz": {255, 210, 70, 255}, "answer": {120, 220, 120, 255},
}

var (
	white = color.NRGBA{255, 255, 255, 255}
	soft  = color.NRGBA{220, 228, 238, 255}
	muted = color.NRGBA{160, 172, 188, 255}
)

func face(size int, bold bool) font.Face { return render.FaceStyle(float64(size), bold) }

func textW(f font.Face, s string) float64 { return render.Width(f, s) }

// wrap breaks text into lines no wider than width (a lone long word stays).
func wrap(text string, f font.Face, width float64) []string {
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		line := ""
		for _, w := range strings.Fields(para) {
			trial := strings.TrimSpace(line + " " + w)
			if textW(f, trial) <= width || line == "" {
				line = trial
			} else {
				lines = append(lines, line)
				line = w
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// block is one paragraph of the card: text (or two columns), size relative
// to the scale, weight, colour and the gap after it.
type block struct {
	text  string
	cols  *[2]string
	rel   float64
	bold  bool
	color color.NRGBA
	gap   float64
}

type laid struct {
	lines [][2]string // [1] is the right column, "" when single
	cols  bool
	face  font.Face
	lineH int
	color color.NRGBA
	gap   int
}

func layoutBlocks(blocks []block, width float64, scale int) ([]laid, int) {
	var out []laid
	total := 0
	for _, b := range blocks {
		size := max(8, int(b.rel*float64(scale)))
		f := face(size, b.bold)
		var lines [][2]string
		widest := 0.0
		limit := width
		if b.cols != nil {
			colw := width/2 - float64(size)
			l, r := wrap(b.cols[0], f, colw), wrap(b.cols[1], f, colw)
			for i := 0; i < max(len(l), len(r)); i++ {
				var row [2]string
				if i < len(l) {
					row[0] = l[i]
				}
				if i < len(r) {
					row[1] = r[i]
				}
				lines = append(lines, row)
				widest = max(widest, textW(f, row[0]), textW(f, row[1]))
			}
			limit = colw
		} else {
			for _, ln := range wrap(b.text, f, width) {
				lines = append(lines, [2]string{ln})
				widest = max(widest, textW(f, ln))
			}
		}
		if widest > limit { // a single word wider than the box
			return nil, 1 << 30
		}
		lh := int(float64(size) * 1.22)
		g := int(b.gap * float64(scale))
		out = append(out, laid{lines, b.cols != nil, f, lh, b.color, g})
		total += lh*len(lines) + g
	}
	return out, total
}

// fitBlocks is the largest scale (font size of a rel 1.0 block) at which
// every block fits.
func fitBlocks(blocks []block, width float64, height int, maxScale float64) []laid {
	lo, hi := 6, max(7, int(maxScale))
	var best []laid
	for lo <= hi {
		mid := (lo + hi) / 2
		l, total := layoutBlocks(blocks, width, mid)
		if l != nil && total <= height {
			best, lo = l, mid+1
		} else {
			hi = mid - 1
		}
	}
	if best == nil {
		best, _ = layoutBlocks(blocks, width, 6)
	}
	return best
}

// Countdown is the quiz timer ring: seconds left of total.
type Countdown struct{ Left, Total int }

// cardFrame draws the translucent rounded box and the accent bar.
func cardFrame(w, h int, opacity int, accent color.NRGBA) (*image.NRGBA, int, int, int) {
	img := render.New(w, h, nil)
	short := min(w, h)
	pad := max(8, int(float64(short)*0.07))
	radius := max(6, int(float64(short)*0.08))
	alpha := uint8(255 * opacity / 100)
	bg := color.NRGBA{8, 18, 32, alpha}
	render.RoundedRect(img, 0, 0, w-1, h-1, radius, bg)
	bar := max(4, int(float64(short)*0.025))
	render.RoundedRect(img, 0, 0, bar*2, h-1, radius, accent)
	render.Set(img, image.Rect(bar, 0, bar*2+1, h), bg)
	return img, short, pad, bar
}

// RenderCard draws an item at exactly w x h. stage is "show" or "answer";
// chatLive changes the quiz footer; cd draws the timer ring on a question.
func RenderCard(it *Item, w, h int, set Settings, stage string, chatLive bool, cd *Countdown) *image.NRGBA {
	w, h = max(64, w), max(48, h)
	if it == nil {
		return render.New(w, h, nil)
	}
	isQuiz := it.Kind == "quiz"
	accentKey := it.Category
	if isQuiz {
		accentKey = "quiz"
		if stage == "answer" {
			accentKey = "answer"
		}
	}
	accent, ok := Accents[accentKey]
	if !ok {
		accent = color.NRGBA{230, 230, 230, 255}
	}
	img, short, pad, bar := cardFrame(w, h, set.Opacity, accent)

	lake := set.Title
	if lake == "" {
		lake = set.LakeName
	}
	if lake == "" {
		lake = "The Lake"
	}
	var header string
	switch {
	case isQuiz && stage == "answer":
		header = strings.ToUpper(lake) + "  ·  ANSWER"
	case isQuiz:
		header = strings.ToUpper(lake) + "  ·  TRIVIA"
	default:
		label, ok := Categories[it.Category]
		if !ok {
			label = "Did You Know"
		}
		header = strings.ToUpper(lake) + "  ·  " + strings.ToUpper(label)
	}
	blocks := []block{{text: header, rel: 0.62, bold: true, color: accent, gap: 0.45}}
	switch {
	case isQuiz && stage != "answer":
		blocks = append(blocks, block{text: it.Question, rel: 1.0, bold: true, color: white, gap: 0.45})
		labels := make([]string, len(it.Choices))
		for i, c := range it.Choices {
			labels[i] = fmt.Sprintf("%c.  %s", "ABCD"[i], c)
		}
		if float64(w) > float64(h)*2.2 && len(labels) == 4 {
			// wide box: two choices per row reads better and fits bigger text
			for _, pair := range [][2]string{{labels[0], labels[1]}, {labels[2], labels[3]}} {
				p := pair
				blocks = append(blocks, block{cols: &p, rel: 0.86, color: soft, gap: 0.12})
			}
		} else {
			for _, l := range labels {
				blocks = append(blocks, block{text: l, rel: 0.86, color: soft, gap: 0.12})
			}
		}
	case isQuiz:
		blocks = append(blocks, block{text: it.Question, rel: 0.7, color: muted, gap: 0.35},
			block{text: fmt.Sprintf("%c.  %s", "ABCD"[it.Answer], it.Choices[it.Answer]), rel: 1.05, bold: true,
				color: Accents["answer"], gap: 0.35})
		if it.Explanation != "" {
			blocks = append(blocks, block{text: it.Explanation, rel: 0.82, color: soft, gap: 0.1})
		}
	default:
		if it.Headline != "" {
			blocks = append(blocks, block{text: it.Headline, rel: 1.0, bold: true, color: white, gap: 0.3})
		}
		blocks = append(blocks, block{text: it.Text, rel: 0.86, color: soft, gap: 0.1})
	}

	footer := ""
	switch {
	case isQuiz && stage != "answer":
		footer = "Answer coming up…"
		if chatLive {
			footer = "Answer in chat with the letter"
			if len(it.Choices) == 4 {
				footer = "Answer in chat: A, B, C or D"
			}
		}
	case set.ShowSources && it.Source != "":
		footer = "Source: " + it.Source
	}
	innerX := bar*2 + pad
	innerW := w - innerX - pad
	footerH := 0
	var ffont font.Face
	if footer != "" {
		fsize := max(9, int(float64(short)*0.065))
		ffont = face(fsize, false)
		footerH = int(float64(fsize) * 1.5)
	}
	availH := h - pad*2 - footerH
	y := pad
	for _, l := range fitBlocks(blocks, float64(innerW), availH, float64(short)*0.13+4) {
		for _, ln := range l.lines {
			render.Text(img, l.face, float64(innerX), float64(y), ln[0], l.color)
			if l.cols {
				render.Text(img, l.face, float64(innerX+innerW/2), float64(y), ln[1], l.color)
			}
			y += l.lineH
		}
		y += l.gap
	}
	contentBottom := y
	timed := cd != nil && isQuiz && stage != "answer" && footerH > 0
	x1, y1 := w-pad, h-int(float64(pad)*0.6)
	// timer ring: as big as the free space under the choices allows
	d := int(max(18, float64(footerH)*1.3, min(float64(short)*0.24, float64(y1-contentBottom))))
	if footer != "" {
		fy := h - pad - footerH + int(float64(footerH)*0.2)
		room := float64(innerW)
		if timed {
			room -= float64(d + pad/2)
		}
		text := []rune(footer)
		for textW(ffont, string(text)) > room && len(text) > 4 {
			text = append(text[:len(text)-2:len(text)-2], '…')
		}
		render.Text(img, ffont, float64(innerX), float64(fy), string(text), muted)
	}
	if timed {
		left, total := max(0, cd.Left), max(1, cd.Total)
		ring := max(2, d/9)
		c := accent
		if left <= 5 {
			c = color.NRGBA{255, 110, 90, 255}
		}
		render.Arc(img, x1-d, y1-d, x1, y1, 0, 360, ring, color.NRGBA{255, 255, 255, 60})
		if left > 0 {
			render.Arc(img, x1-d, y1-d, x1, y1, -90, -90+360*min(1, float64(left)/float64(total)), ring, c)
		}
		label := fmt.Sprint(left)
		rel := 0.5
		if len(label) >= 3 {
			rel = 0.36
		}
		render.TextCentered(img, face(max(8, int(float64(d)*rel)), true), float64(x1)-float64(d)/2,
			float64(y1)-float64(d)/2, label, white)
	}
	return img
}

// SampleItem is a real library fact if there is one, else a placeholder
// (the WebUI's layout preview).
func (s *Store) SampleItem() Item {
	var best *Item
	for _, it := range s.LoadBank().Items {
		if it.Kind == "fact" && (best == nil || len([]rune(it.Text)) > len([]rune(best.Text))) {
			c := it
			best = &c
		}
	}
	if best != nil {
		return *best
	}
	return Item{Kind: "fact", Category: "history", Headline: "Your facts appear here",
		Text: "Drag this box anywhere and resize it. The card is redrawn at the exact size " +
			"you choose, so the text stays sharp and re-flows to fit.", Source: "example.org"}
}

// ---- leaderboard card ---------------------------------------------------------

// BoardTitle is the leaderboard heading.
func BoardTitle(set Settings) string {
	if set.LeaderboardTitle != "" {
		return set.LeaderboardTitle
	}
	lake := set.Title
	if lake == "" {
		lake = set.LakeName
	}
	if lake == "" {
		lake = "Lake"
	}
	return lake + " Trivia Leaderboard"
}

// thousands formats 1234567 as 1,234,567.
func thousands(n int) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// RenderLeaderboard draws the leaderboard at exactly w x h.
func RenderLeaderboard(rows []Player, w, h int, set Settings) *image.NRGBA {
	w, h = max(64, w), max(48, h)
	gold := Accents["quiz"]
	img, short, pad, bar := cardFrame(w, h, set.Opacity, gold)
	x0 := bar*2 + pad
	innerW := float64(w - x0 - pad)
	title := strings.ToUpper(BoardTitle(set))
	longest := ""
	for _, p := range rows {
		if len([]rune(p.Name)) > len([]rune(longest)) {
			longest = p.Name
		}
	}
	rows = rows[:min(len(rows), max(1, set.LeaderboardSize))]
	type fit struct {
		ok           bool
		tfont, rfont font.Face
		th, rh, size int
	}
	layout := func(size int) fit {
		tf, rf := face(max(8, int(float64(size)*0.7)), true), face(size, true)
		th, rh := int(float64(size)*0.7*1.5), int(float64(size)*1.3)
		total := th + rh*len(rows)
		// names shrink the text rather than being cut off, down to a floor
		nameRoom := innerW - textW(rf, "0. 0,000 pts") - float64(size)
		namesFit := float64(size) <= float64(short)*0.07 || textW(rf, longest) <= nameRoom
		return fit{total <= h-pad*2 && namesFit && textW(tf, title) <= innerW, tf, rf, th, rh, size}
	}
	lo, hi := 6, max(7, int(float64(short)*0.16)+4)
	var best *fit
	for lo <= hi {
		mid := (lo + hi) / 2
		if f := layout(mid); f.ok {
			best, lo = &f, mid+1
		} else {
			hi = mid - 1
		}
	}
	if best == nil {
		f := layout(6)
		best = &f
	}
	y := pad
	render.Text(img, best.tfont, float64(x0), float64(y), title, gold)
	y += best.th
	medal := []color.NRGBA{{255, 210, 70, 255}, {200, 208, 220, 255}, {215, 150, 95, 255}}
	for i, p := range rows {
		pts := thousands(p.Points) + " pts"
		pw := textW(best.rfont, pts)
		rw := textW(best.rfont, "0. ")
		name := []rune(p.Name)
		room := innerW - rw - pw - float64(best.size)
		for textW(best.rfont, string(name)) > room && len(name) > 2 {
			name = append(name[:len(name)-2:len(name)-2], '…')
		}
		c := soft
		if i < 3 {
			c = medal[i]
		}
		render.Text(img, best.rfont, float64(x0), float64(y), fmt.Sprintf("%d.", i+1), c)
		render.Text(img, best.rfont, float64(x0)+rw, float64(y), string(name), white)
		render.Text(img, best.rfont, float64(x0)+innerW-pw, float64(y), pts, c)
		y += best.rh
	}
	return img
}
