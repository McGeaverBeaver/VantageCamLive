// Package render is the small 2D toolkit behind every overlay: fonts, text,
// rectangles, image loading, fit/cover resizing and atomic PNG writes. It
// replaces what the Python version did with Pillow.
package render

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"  // decoders for sponsor logos and backgrounds
	_ "image/jpeg" //
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/webp" //
)

// FontCandidates are tried in order for the overlay typeface (DejaVu Sans
// Bold, as in the Python version). VANTAGECAM_FONT overrides; the Windows
// installer ships the file next to the executable. If none loads, Go Bold
// (embedded) is used.
func FontCandidates() []string {
	c := []string{os.Getenv("VANTAGECAM_FONT")}
	if exe, err := os.Executable(); err == nil {
		c = append(c, filepath.Join(filepath.Dir(exe), "fonts", "DejaVuSans-Bold.ttf"))
	}
	c = append(c,
		"/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/TTF/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/dejavu/DejaVuSans-Bold.ttf",
	)
	if runtime.GOOS == "windows" {
		win := os.Getenv("WINDIR")
		if win == "" {
			win = `C:\Windows`
		}
		c = append(c, filepath.Join(win, "Fonts", "DejaVuSans-Bold.ttf"),
			filepath.Join(win, "Fonts", "segoeuib.ttf"), filepath.Join(win, "Fonts", "arialbd.ttf"))
	}
	return c
}

var (
	fontOnce sync.Once
	theFont  *opentype.Font
	faceMu   sync.Mutex
	faces    = map[float64]font.Face{}
)

func loadFont() *opentype.Font {
	fontOnce.Do(func() {
		for _, p := range FontCandidates() {
			if p == "" {
				continue
			}
			if data, err := os.ReadFile(p); err == nil {
				if f, err := opentype.Parse(data); err == nil {
					theFont = f
					return
				}
			}
		}
		theFont, _ = opentype.Parse(gobold.TTF)
	})
	return theFont
}

// Face returns the overlay font at a pixel size (cached).
func Face(size float64) font.Face {
	faceMu.Lock()
	defer faceMu.Unlock()
	if f, ok := faces[size]; ok {
		return f
	}
	f, err := opentype.NewFace(loadFont(), &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		panic(err) // the embedded font always parses
	}
	faces[size] = f
	return f
}

// HasGlyph reports whether the overlay font can draw r.
func HasGlyph(size float64, r rune) bool {
	_, ok := Face(size).GlyphAdvance(r)
	return ok
}

// Width is the advance width of s (Pillow's getlength/textlength).
func Width(face font.Face, s string) float64 {
	return float64(font.MeasureString(face, s)) / 64
}

// InkBox is the drawn extent of s relative to a Pillow-style anchor at the
// top-left of the ascender line: (x0, y0, x1, y1), as textbbox((0,0), s).
func InkBox(face font.Face, s string) (x0, y0, x1, y1 float64) {
	b, _ := font.BoundString(face, s)
	asc := float64(face.Metrics().Ascent) / 64
	return float64(b.Min.X) / 64, float64(b.Min.Y)/64 + asc, float64(b.Max.X) / 64, float64(b.Max.Y)/64 + asc
}

// Text draws s with its top-left at (x, y) like Pillow's draw.text: y is the
// top of the ascender, not the baseline. Colours blend over dst.
func Text(dst draw.Image, face font.Face, x, y float64, s string, c color.Color) {
	asc := float64(face.Metrics().Ascent) / 64
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face,
		Dot: fixed.Point26_6{X: fixed.Int26_6(x * 64), Y: fixed.Int26_6((y + asc) * 64)}}
	d.DrawString(s)
}

// Fill paints r with c, blending (Pillow's rectangle fill on RGBA replaces;
// use Set for that).
func Fill(dst draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(dst, r, image.NewUniform(c), image.Point{}, draw.Over)
}

// Set paints r with c, replacing what was there.
func Set(dst draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(dst, r, image.NewUniform(c), image.Point{}, draw.Src)
}

// New is a transparent (or filled) canvas in straight alpha, like Pillow's
// RGBA mode (premultiplied storage would lose precision on translucent
// overlays).
func New(w, h int, fill color.Color) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	if fill != nil {
		Set(img, img.Bounds(), fill)
	}
	return img
}

// Paste composites src at (x, y) using its own alpha.
func Paste(dst draw.Image, src image.Image, x, y int) {
	b := src.Bounds()
	draw.Draw(dst, image.Rect(x, y, x+b.Dx(), y+b.Dy()), src, b.Min, draw.Over)
}

// Load decodes a PNG, JPEG, GIF or WebP file.
func Load(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

// Scale resizes src to w x h with a high-quality kernel (Catmull-Rom, close
// to Pillow's LANCZOS for downscaling).
func Scale(src image.Image, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, max(1, w), max(1, h)))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

// Contain fits src inside w x h keeping its aspect ratio, centred
// horizontally and top-aligned on a transparent canvas (sponsor logos).
func Contain(src image.Image, w, h int) *image.NRGBA {
	b := src.Bounds()
	ratio := min(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()))
	nw, nh := max(1, int(float64(b.Dx())*ratio)), max(1, int(float64(b.Dy())*ratio))
	out := New(w, h, nil)
	Paste(out, Scale(src, nw, nh), (w-nw)/2, 0)
	return out
}

// Cover scales src to cover w x h and crops the centre (scene backgrounds).
func Cover(src image.Image, w, h int) *image.NRGBA {
	b := src.Bounds()
	scale := max(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()))
	sw, sh := max(1, int(float64(b.Dx())*scale)), max(1, int(float64(b.Dy())*scale))
	scaled := Scale(src, sw, sh)
	out := New(w, h, nil)
	left, top := (sw-w)/2, (sh-h)/2
	draw.Draw(out, out.Bounds(), scaled, image.Pt(left, top), draw.Src)
	return out
}

// Encode returns img as PNG bytes.
func Encode(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteFileAtomic writes data via a temporary file and a rename, so FFmpeg
// never reads a half-written overlay.
func WriteFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// SavePNG writes img to path atomically.
func SavePNG(path string, img image.Image) error {
	data, err := Encode(img)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, data)
}

// Blank writes a fully transparent w x h PNG.
func Blank(path string, w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("bad size %dx%d", w, h)
	}
	return SavePNG(path, New(w, h, nil))
}

// Hex parses #rrggbb.
func Hex(s string, fallback color.RGBA) color.RGBA {
	var r, g, b uint8
	if len(s) == 7 && s[0] == '#' {
		if _, err := fmt.Sscanf(s[1:], "%02x%02x%02x", &r, &g, &b); err == nil {
			return color.RGBA{r, g, b, 255}
		}
	}
	return fallback
}

// RGBA is shorthand for a non-premultiplied colour.
func RGBA(r, g, b, a uint8) color.NRGBA { return color.NRGBA{r, g, b, a} }

// PastePIL composites src at (x, y) the way Pillow's im.paste(src, pos, src)
// does: every channel, alpha included, is mixed by the source alpha in
// straight (non-premultiplied) colour. A semi-transparent layer pasted onto
// a transparent canvas ends up with alpha a*a/255 - the overlay look viewers
// already know, so the Go version keeps it.
func PastePIL(dst draw.Image, src image.Image, x, y int) {
	sb := src.Bounds()
	db := dst.Bounds()
	for sy := sb.Min.Y; sy < sb.Max.Y; sy++ {
		dy := y + sy - sb.Min.Y
		if dy < db.Min.Y || dy >= db.Max.Y {
			continue
		}
		for sx := sb.Min.X; sx < sb.Max.X; sx++ {
			dx := x + sx - sb.Min.X
			if dx < db.Min.X || dx >= db.Max.X {
				continue
			}
			s := color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA)
			if s.A == 0 {
				continue
			}
			if s.A == 255 {
				dst.Set(dx, dy, s)
				continue
			}
			d := color.NRGBAModel.Convert(dst.At(dx, dy)).(color.NRGBA)
			m, n := uint32(s.A), 255-uint32(s.A)
			mix := func(a, b uint8) uint8 { return uint8((uint32(a)*m + uint32(b)*n + 127) / 255) }
			dst.Set(dx, dy, color.NRGBA{mix(s.R, d.R), mix(s.G, d.G), mix(s.B, d.B), mix(s.A, d.A)})
		}
	}
}
