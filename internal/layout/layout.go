// Package layout is the overlay layout store, a port of overlay_layout.py.
//
// Coordinates are in the 2560x1440 composition canvas the encoder builds
// before the final scale, so a saved layout looks the same at 1080p, 1440p
// or 4K. Stored as overlay_layout.json in the config folder (same format as
// the Python version). overlay_layout.sh is still written beside it for the
// Python modules that read it during the transition.
package layout

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
)

// Canvas size of the composition.
const (
	CanvasW = 2560
	CanvasH = 1440
	MinSize = 32
)

// Slots in their fixed order, with WebUI labels.
var Slots = []string{"tl", "tr", "weather", "facts"}

// Labels for the WebUI.
var Labels = map[string]string{
	"tl":      "Sponsor — Top Left",
	"tr":      "Sponsor — Top Right",
	"weather": "Weather + Alerts",
	"facts":   "Lake Facts & Trivia",
}

// Box is one overlay position.
type Box struct {
	X       int  `json:"x"`
	Y       int  `json:"y"`
	W       int  `json:"w"`
	H       int  `json:"h"`
	Enabled bool `json:"enabled"`
}

// Layout maps slot to box.
type Layout map[string]Box

// Store reads and writes one overlay_layout.json.
type Store struct {
	JSONPath string
	ShPath   string
	Getenv   func(string) string
}

// Default is the store in the config folder.
func Default() *Store {
	return &Store{JSONPath: paths.Config("overlay_layout.json"), ShPath: paths.Config("overlay_layout.sh")}
}

func (s *Store) getenv(k string) string {
	if s.Getenv != nil {
		return s.Getenv(k)
	}
	return os.Getenv(k)
}

func toInt(v any, fallback int) int {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return fallback
		}
		return int(math.RoundToEven(t))
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return fallback
		}
		return int(math.RoundToEven(f))
	case bool:
		if t {
			return 1
		}
		return 0
	}
	return fallback
}

// truthy mirrors Python's bool() on a JSON value.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// Defaults match the historical 20px-margin corners.
func (s *Store) Defaults() Layout {
	tl := toInt(orDefault(s.getenv("SCALE_TL"), "500"), 500)
	tr := toInt(orDefault(s.getenv("SCALE_TR"), "400"), 400)
	wx, wy := 900, 500
	return Layout{
		"tl":      {20, 20, tl, tl, true},
		"tr":      {CanvasW - tr - 20, 20, tr, tr, true},
		"weather": {CanvasW - wx - 20, CanvasH - wy - 20, wx, wy, true},
		// Off until Lake Facts is turned on, so installs without it never
		// pay for an extra blend.
		"facts": {20, CanvasH - 420 - 20, 1100, 420, false},
	}
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func clamp(v, lo, hi int) int { return max(lo, min(hi, v)) }

// sanitize clamps one box so it always lands fully inside the canvas.
func sanitize(box map[string]any, fb Box) Box {
	w := clamp(toInt(box["w"], fb.W), MinSize, CanvasW)
	h := clamp(toInt(box["h"], fb.H), MinSize, CanvasH)
	x := clamp(toInt(box["x"], fb.X), 0, CanvasW-w)
	y := clamp(toInt(box["y"], fb.Y), 0, CanvasH-h)
	enabled := fb.Enabled
	if v, ok := box["enabled"]; ok {
		enabled = truthy(v)
	}
	return Box{x, y, w, h, enabled}
}

// Load returns the current layout, falling back to defaults for anything
// missing or invalid.
func (s *Store) Load() Layout {
	base := s.Defaults()
	raw, err := os.ReadFile(s.JSONPath)
	if err != nil {
		return base
	}
	var stored any
	if json.Unmarshal(raw, &stored) != nil {
		return base
	}
	top, _ := stored.(map[string]any)
	overlays := map[string]any(top)
	if o, ok := top["overlays"]; ok {
		overlays, _ = o.(map[string]any)
	}
	out := Layout{}
	for slot, fb := range base {
		if box, ok := overlays[slot].(map[string]any); ok {
			out[slot] = sanitize(box, fb)
		} else {
			out[slot] = fb
		}
	}
	return out
}

// ShellFragment is the integer-only shell form the Python modules source.
func ShellFragment(l Layout) string {
	var b strings.Builder
	for _, slot := range Slots {
		box := l[slot]
		p := "LAYOUT_" + strings.ToUpper(slot)
		en := 0
		if box.Enabled {
			en = 1
		}
		fmt.Fprintf(&b, "%s_X=%d\n%s_Y=%d\n%s_W=%d\n%s_H=%d\n%s_ENABLED=%d\n", p, box.X, p, box.Y, p, box.W, p, box.H, p, en)
	}
	return b.String()
}

func atomicWrite(path, text string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, path)
}

func (s *Store) marshal(l Layout) string {
	var b strings.Builder
	fmt.Fprintf(&b, "{\n  \"canvas\": {\n    \"width\": %d,\n    \"height\": %d\n  },\n  \"overlays\": {\n", CanvasW, CanvasH)
	for i, slot := range Slots {
		box := l[slot]
		fmt.Fprintf(&b, "    %q: {\n      \"x\": %d,\n      \"y\": %d,\n      \"w\": %d,\n      \"h\": %d,\n      \"enabled\": %t\n    }",
			slot, box.X, box.Y, box.W, box.H, box.Enabled)
		if i < len(Slots)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  }\n}")
	return b.String()
}

// Save persists a sanitized layout (JSON plus the shell fragment).
func (s *Store) Save(l Layout) (Layout, error) {
	base := s.Defaults()
	clean := Layout{}
	for slot, fb := range base {
		box, ok := l[slot]
		if !ok {
			clean[slot] = fb
			continue
		}
		clean[slot] = sanitize(map[string]any{"x": float64(box.X), "y": float64(box.Y), "w": float64(box.W),
			"h": float64(box.H), "enabled": box.Enabled}, fb)
	}
	if err := atomicWrite(s.JSONPath, s.marshal(clean)); err != nil {
		return clean, err
	}
	return clean, atomicWrite(s.ShPath, ShellFragment(clean))
}

// SaveRaw persists boxes as the browser sent them, sanitized against the
// defaults like overlay_layout.save (a missing slot or field gets its default).
func (s *Store) SaveRaw(raw map[string]any) (Layout, error) {
	l := Layout{}
	for slot, fb := range s.Defaults() {
		box, _ := raw[slot].(map[string]any)
		l[slot] = sanitize(box, fb)
	}
	return s.Save(l)
}

// Sync rewrites the shell fragment from what is stored and returns the layout.
func (s *Store) Sync() Layout {
	l := s.Load()
	_ = atomicWrite(s.ShPath, ShellFragment(l))
	return l
}
