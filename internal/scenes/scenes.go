// Package scenes is the library of "away" cards that can take over the
// broadcast without restarting the encoder. The pipeline always blends one
// full-frame overlay, scene_layer.png, read through a looping playlist;
// swapping that file changes what viewers see within a second while the
// RTMP session stays up. Live is a transparent frame, away an opaque card.
// Same files as scenes.py (scenes.json, scenes/<id>.png, program_state).
package scenes

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/font"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Canvas size of every scene and of the layer.
const (
	CanvasW = 2560
	CanvasH = 1440
	// LayerSegment is how long each playlist entry lasts: the upper bound on
	// how long a take waits to appear on air.
	LayerSegment = 1
)

// The two nominated scenes, deliberately distinct: one when the camera
// fails, one to go away with on purpose.
const (
	FallbackID = "technical"
	AwayID     = "away"
)

var (
	idRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	hexRE  = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	imgExt = []string{".png", ".jpg", ".jpeg", ".webp"}
)

// Scene is one card.
type Scene struct {
	Name         string `json:"name"`
	Headline     string `json:"headline"`
	Subtitle     string `json:"subtitle"`
	BGColor      string `json:"bg_color"`
	TextColor    string `json:"text_color"`
	AccentColor  string `json:"accent_color"`
	Background   string `json:"background"`
	ShowLocation bool   `json:"show_location"`
	ShowClock    bool   `json:"show_clock"`
}

// DefaultScene is the template for a new scene.
func DefaultScene() Scene {
	return Scene{Name: "New Scene", Headline: "Back Soon", BGColor: "#12121e", TextColor: "#ffffff",
		AccentColor: "#6496ff", ShowLocation: true, ShowClock: true}
}

// DefaultScenes is the starter library.
func DefaultScenes() map[string]Scene {
	return map[string]Scene{
		"technical": {Name: "Technical Difficulties", Headline: "We'll Be Right Back",
			Subtitle: "Experiencing technical difficulties - stream will resume shortly",
			BGColor:  "#12121e", TextColor: "#ffffff", AccentColor: "#6496ff", ShowLocation: true, ShowClock: true},
		"away": {Name: "Away", Headline: "Back Soon", Subtitle: "The live view returns shortly",
			BGColor: "#0d1b2a", TextColor: "#ffffff", AccentColor: "#4cc9f0", ShowLocation: true, ShowClock: true},
		"closed": {Name: "Closed For The Season", Headline: "Closed For The Season",
			Subtitle: "The camera returns in the spring - thanks for watching",
			BGColor:  "#1b2432", TextColor: "#ffffff", AccentColor: "#ffb703", ShowLocation: true},
	}
}

func cleanStr(v any, fallback string, limit int) string {
	if v == nil {
		return fallback
	}
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case bool:
		s = map[bool]string{true: "True", false: "False"}[x]
	default:
		b, _ := json.Marshal(x)
		s = string(b)
	}
	s = strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(s))
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

func cleanColor(v any, fallback string) string {
	if s := cleanStr(v, "", 7); hexRE.MatchString(s) {
		return s
	}
	return fallback
}

func cleanBackground(v any) string {
	s := filepath.Base(strings.ReplaceAll(cleanStr(v, "", 120), `\`, "/"))
	if s == "" || s == "." || strings.HasPrefix(s, ".") {
		return ""
	}
	low := strings.ToLower(s)
	for _, e := range imgExt {
		if strings.HasSuffix(low, e) {
			return s
		}
	}
	return ""
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Sanitize turns untrusted input (WebUI, scenes.json) into a valid scene,
// taking missing fields from fallback.
func Sanitize(raw map[string]any, fallback *Scene) Scene {
	fb := DefaultScene()
	if fallback != nil {
		fb = *fallback
	}
	if raw == nil {
		raw = map[string]any{}
	}
	boolOr := func(k string, d bool) bool {
		if v, ok := raw[k]; ok {
			return truthy(v)
		}
		return d
	}
	name := cleanStr(raw["name"], fb.Name, 60)
	if name == "" {
		name = fb.Name
	}
	return Scene{
		Name:         name,
		Headline:     cleanStr(raw["headline"], fb.Headline, 80),
		Subtitle:     cleanStr(raw["subtitle"], fb.Subtitle, 160),
		BGColor:      cleanColor(raw["bg_color"], fb.BGColor),
		TextColor:    cleanColor(raw["text_color"], fb.TextColor),
		AccentColor:  cleanColor(raw["accent_color"], fb.AccentColor),
		Background:   cleanBackground(raw["background"]),
		ShowLocation: boolOr("show_location", fb.ShowLocation),
		ShowClock:    boolOr("show_clock", fb.ShowClock),
	}
}

// AsMap converts a scene back to the loose form Sanitize accepts.
func (s Scene) AsMap() map[string]any {
	data, _ := json.Marshal(s)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

// State is scenes.json.
type State struct {
	Scenes   map[string]Scene `json:"scenes"`
	Program  string           `json:"program"` // "live" or a scene id
	Fallback string           `json:"fallback_scene"`
	Away     string           `json:"away_scene"`
	Preview  *string          `json:"preview"`
}

// Library manages the scenes under Dir (the config folder).
type Library struct {
	Dir      string
	Location string // WEATHER_LOCATION, shown on cards
	Now      func() time.Time
	mu       sync.Mutex
}

func (l *Library) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Library) p(parts ...string) string {
	return filepath.Join(append([]string{l.Dir}, parts...)...)
}

// Paths the pipeline and the WebUI use.
func (l *Library) StoreFile() string      { return l.p("scenes.json") }
func (l *Library) ScenesDir() string      { return l.p("scenes") }
func (l *Library) BackgroundsDir() string { return l.p("scenes", "backgrounds") }
func (l *Library) LayerPNG() string       { return l.p("scene_layer.png") }
func (l *Library) LayerList() string      { return l.p("scene_layer.txt") }
func (l *Library) ClearPNG() string       { return l.p("scene_clear.png") }
func (l *Library) ProgramFile() string    { return l.p("program_state") }
func (l *Library) FallbackPNG() string    { return l.p("fallback.png") }
func (l *Library) ScenePNG(id string) string {
	return filepath.Join(l.ScenesDir(), id+".png")
}

func (l *Library) ensureDirs() {
	_ = os.MkdirAll(l.BackgroundsDir(), 0o755)
}

func sortedKeys(m map[string]Scene) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// read loads and repairs scenes.json.
func (l *Library) read() State {
	var raw struct {
		Scenes   map[string]map[string]any `json:"scenes"`
		Program  any                       `json:"program"`
		Fallback any                       `json:"fallback_scene"`
		Away     any                       `json:"away_scene"`
		Preview  any                       `json:"preview"`
	}
	if data, err := os.ReadFile(l.StoreFile()); err == nil {
		_ = json.Unmarshal(data, &raw)
	}
	st := State{Scenes: map[string]Scene{}}
	if len(raw.Scenes) == 0 {
		raw.Scenes = map[string]map[string]any{}
		for id, s := range DefaultScenes() {
			raw.Scenes[id] = s.AsMap()
		}
	}
	for id, s := range raw.Scenes {
		id = strings.ToLower(id)
		if idRE.MatchString(id) {
			st.Scenes[id] = Sanitize(s, nil)
		}
	}
	if len(st.Scenes) == 0 {
		for id, s := range DefaultScenes() {
			st.Scenes[id] = Sanitize(s.AsMap(), nil)
		}
	}
	str := func(v any) string { s, _ := v.(string); return s }
	has := func(id string) bool { _, ok := st.Scenes[id]; return ok }
	st.Program = str(raw.Program)
	if st.Program != "live" && !has(st.Program) {
		st.Program = "live"
	}
	st.Fallback = str(raw.Fallback)
	if !has(st.Fallback) {
		if has(FallbackID) {
			st.Fallback = FallbackID
		} else {
			st.Fallback = sortedKeys(st.Scenes)[0]
		}
	}
	st.Away = str(raw.Away)
	if !has(st.Away) {
		if has(AwayID) {
			st.Away = AwayID
		} else {
			st.Away = st.Fallback
		}
	}
	if p := str(raw.Preview); p == "live" || has(p) {
		st.Preview = &p
	}
	return st
}

func (l *Library) write(st State) error {
	l.ensureDirs()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(l.StoreFile(), data)
}

// Load returns the stored state.
func (l *Library) Load() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.read()
}

// ---- rendering --------------------------------------------------------------

func rgb(hex string, fb color.RGBA) color.RGBA { return render.Hex(hex, fb) }

// fit returns the largest face (step 4, floor min) at which s fits maxW.
func fit(s string, maxW float64, start, floor int) font.Face {
	for size := start; size > floor; size -= 4 {
		if f := render.Face(float64(size)); render.Width(f, s) <= maxW {
			return f
		}
	}
	return render.Face(float64(floor))
}

// Render draws one scene, opaque, at w x h.
func (l *Library) Render(sc Scene, w, h int) *image.NRGBA {
	sc = Sanitize(sc.AsMap(), nil)
	bg := rgb(sc.BGColor, color.RGBA{18, 18, 30, 255})
	fg := rgb(sc.TextColor, color.RGBA{255, 255, 255, 255})
	accent := rgb(sc.AccentColor, color.RGBA{100, 150, 255, 255})
	img := render.New(w, h, bg)

	// Optional background photo, cover-fitted and dimmed so text stays legible
	if sc.Background != "" {
		if photo, err := render.Load(filepath.Join(l.BackgroundsDir(), sc.Background)); err == nil {
			draw.Draw(img, img.Bounds(), render.Cover(photo, w, h), image.Point{}, draw.Src)
			render.Fill(img, img.Bounds(), color.NRGBA{0, 0, 0, 120})
		}
	}
	cx := float64(w / 2)
	y := float64(h/2 - int(float64(h)*0.06))
	if sc.Headline != "" {
		f := fit(sc.Headline, float64(int(float64(w)*0.84)), int(float64(h)*0.115), 24)
		tw := render.Width(f, sc.Headline)
		_, y0, _, y1 := render.InkBox(f, sc.Headline)
		x := cx - tw/2
		render.Text(img, f, x+5, y+5, sc.Headline, color.NRGBA{0, 0, 0, 190})
		render.Text(img, f, x, y, sc.Headline, fg)
		y += float64(int(y1-y0)) + float64(int(float64(h)*0.05))
	}
	if sc.Subtitle != "" {
		f := fit(sc.Subtitle, float64(int(float64(w)*0.78)), int(float64(h)*0.038), 24)
		x := cx - render.Width(f, sc.Subtitle)/2
		render.Text(img, f, x+3, y+3, sc.Subtitle, color.NRGBA{0, 0, 0, 170})
		render.Text(img, f, x, y, sc.Subtitle, color.NRGBA{210, 210, 215, 255})
	}
	// Accent rule above the headline
	ruleW := int(float64(w) * 0.12)
	ruleY := h/2 - int(float64(h)*0.10)
	render.Set(img, image.Rect(w/2-ruleW/2, ruleY, w/2+ruleW/2+1, ruleY+7), accent)
	if sc.ShowLocation && l.Location != "" {
		f := render.Face(float64(int(float64(h) * 0.032)))
		render.Text(img, f, cx-render.Width(f, l.Location)/2, float64(ruleY-int(float64(h)*0.06)), l.Location, accent)
	}
	if sc.ShowClock {
		stamp := l.now().Format("2006-01-02 15:04")
		f := render.Face(float64(int(float64(h) * 0.028)))
		render.Text(img, f, float64(w)-render.Width(f, stamp)-float64(int(float64(w)*0.02)),
			float64(h-int(float64(h)*0.07)), stamp, color.NRGBA{140, 140, 150, 255})
	}
	return img
}

// renderToDisk draws scenes/<id>.png.
func (l *Library) renderToDisk(id string, sc Scene) error {
	l.ensureDirs()
	return render.SavePNG(l.ScenePNG(id), l.Render(sc, CanvasW, CanvasH))
}

// RenderScene draws one stored scene's card to disk (ErrUnknown if missing).
func (l *Library) RenderScene(id string) error {
	sc, ok := l.Load().Scenes[id]
	if !ok {
		return ErrUnknown
	}
	return l.renderToDisk(id, sc)
}

// ValidID reports whether id is a well-formed scene id.
func ValidID(id string) bool { return idRE.MatchString(id) }

// RenderAll redraws every scene (the clock on them moves).
func (l *Library) RenderAll() []string {
	st := l.Load()
	for id, sc := range st.Scenes {
		_ = l.renderToDisk(id, sc)
	}
	return sortedKeys(st.Scenes)
}

// ---- the layer ----------------------------------------------------------------

// ensureLayer creates the transparent frame and the playlist the encoder
// reads (rewritten every boot: it embeds an absolute path).
func (l *Library) ensureLayer() error {
	l.ensureDirs()
	if _, err := os.Stat(l.ClearPNG()); err != nil {
		if err := render.Blank(l.ClearPNG(), CanvasW, CanvasH); err != nil {
			return err
		}
	}
	q := "'" + strings.ReplaceAll(filepath.ToSlash(l.LayerPNG()), "'", `'\''`) + "'"
	list := fmt.Sprintf("file %s\nduration %d\nfile %s\n", q, LayerSegment, q)
	if err := render.WriteFileAtomic(l.LayerList(), []byte(list)); err != nil {
		return err
	}
	if _, err := os.Stat(l.LayerPNG()); err != nil {
		return copyAtomic(l.ClearPNG(), l.LayerPNG())
	}
	return nil
}

func copyAtomic(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(dst, data)
}

// applyLayer points the live layer at "live" (transparent) or a scene card.
func (l *Library) applyLayer(st State, program string) error {
	if err := l.ensureLayer(); err != nil {
		return err
	}
	src := l.ClearPNG()
	if program != "live" {
		src = l.ScenePNG(program)
		if _, err := os.Stat(src); err != nil {
			sc, ok := st.Scenes[program]
			if !ok {
				return fmt.Errorf("unknown scene %q", program)
			}
			if err := l.renderToDisk(program, sc); err != nil {
				return err
			}
		}
	}
	if err := copyAtomic(src, l.LayerPNG()); err != nil {
		return err
	}
	_ = render.WriteFileAtomic(l.ProgramFile(), []byte(program))
	return nil
}

// syncFallback keeps fallback.png (the camera-failure pipeline's input) as
// the nominated fallback scene's card.
func (l *Library) syncFallback(st State) bool {
	path := l.ScenePNG(st.Fallback)
	if _, err := os.Stat(path); err != nil {
		if l.renderToDisk(st.Fallback, st.Scenes[st.Fallback]) != nil {
			return false
		}
	}
	return copyAtomic(path, l.FallbackPNG()) == nil
}

// Init is the boot step: defaults on disk, every scene rendered, the layer
// matching the stored program, fallback.png in sync.
func (l *Library) Init() (State, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureDirs()
	st := l.read()
	if err := l.write(st); err != nil {
		return st, err
	}
	if err := l.ensureLayer(); err != nil {
		return st, err
	}
	for id, sc := range st.Scenes {
		_ = l.renderToDisk(id, sc)
	}
	if err := l.applyLayer(st, st.Program); err != nil {
		_ = l.applyLayer(st, "live")
	}
	if !l.syncFallback(st) {
		return st, errors.New("could not render the fallback scene")
	}
	return st, nil
}

// View is what the WebUI shows (scenes.py state()).
type View struct {
	Program     string           `json:"program"`
	Preview     string           `json:"preview"`
	OnAir       string           `json:"on_air"` // camera | scene
	ProgramName string           `json:"program_name"`
	PreviewName string           `json:"preview_name"`
	Fallback    string           `json:"fallback_scene"`
	Away        string           `json:"away_scene"`
	Scenes      map[string]Scene `json:"scenes"`
}

func resolvePreview(st State) string {
	if st.Preview != nil && *st.Preview != "" {
		return *st.Preview
	}
	if st.Program == "live" {
		return st.Away
	}
	return "live"
}

func viewOf(st State) View {
	name := func(id string) string {
		if id == "live" {
			return "Camera"
		}
		if s, ok := st.Scenes[id]; ok {
			return s.Name
		}
		return id
	}
	pv := resolvePreview(st)
	onAir := "scene"
	if st.Program == "live" {
		onAir = "camera"
	}
	return View{Program: st.Program, Preview: pv, OnAir: onAir, ProgramName: name(st.Program), PreviewName: name(pv),
		Fallback: st.Fallback, Away: st.Away, Scenes: st.Scenes}
}

// View returns the current state for the WebUI.
func (l *Library) View() View { return viewOf(l.Load()) }

// Take puts "live" or a scene on air. A take swaps the buses, so Preview
// shows what you would cut back to.
func (l *Library) Take(target string) (bool, string, View) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	if _, ok := st.Scenes[target]; target != "live" && !ok {
		return false, fmt.Sprintf("unknown scene '%s'", target), viewOf(st)
	}
	prev := st.Program
	st.Program = target
	if prev != target {
		st.Preview = &prev
	}
	if err := l.write(st); err != nil {
		return false, err.Error(), viewOf(st)
	}
	if err := l.applyLayer(st, target); err != nil {
		return false, "scene saved but the layer could not be swapped: " + err.Error(), viewOf(st)
	}
	if target == "live" {
		return true, "Camera is on air.", viewOf(st)
	}
	return true, fmt.Sprintf("'%s' is on air.", st.Scenes[target].Name), viewOf(st)
}

// SetPreview chooses the Preview bus ("" = the sensible opposite).
func (l *Library) SetPreview(target string) (bool, string, View) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	if _, ok := st.Scenes[target]; target != "" && target != "live" && !ok {
		return false, fmt.Sprintf("unknown scene '%s'", target), viewOf(st)
	}
	if target == "" {
		st.Preview = nil
	} else {
		st.Preview = &target
	}
	_ = l.write(st)
	return true, "Preview set.", viewOf(st)
}

// Save creates or edits a scene and refreshes everything that shows it.
func (l *Library) Save(id string, raw map[string]any) (Scene, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	id = strings.ToLower(strings.TrimSpace(id))
	if !idRE.MatchString(id) {
		return Scene{}, errors.New("scene id must be lowercase letters, digits, - or _ (max 40)")
	}
	var fb *Scene
	if old, ok := st.Scenes[id]; ok {
		fb = &old
	}
	sc := Sanitize(raw, fb)
	st.Scenes[id] = sc
	if err := l.write(st); err != nil {
		return sc, err
	}
	if err := l.renderToDisk(id, sc); err != nil {
		return sc, err
	}
	if st.Program == id { // the card on air updates instantly
		_ = l.applyLayer(st, id)
	}
	if st.Fallback == id {
		l.syncFallback(st)
	}
	return sc, nil
}

// ErrUnknown is returned for a scene id that does not exist.
var ErrUnknown = errors.New("unknown scene")

// Delete removes a scene (never the last one, nor the one on air).
func (l *Library) Delete(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	if _, ok := st.Scenes[id]; !ok {
		return ErrUnknown
	}
	if len(st.Scenes) <= 1 {
		return errors.New("at least one scene must remain")
	}
	if st.Program == id {
		return errors.New("that scene is on air - take the camera back first")
	}
	delete(st.Scenes, id)
	first := sortedKeys(st.Scenes)[0]
	if st.Fallback == id {
		st.Fallback = first
	}
	if st.Away == id {
		st.Away = first
	}
	if st.Preview != nil && *st.Preview == id {
		st.Preview = nil
	}
	if err := l.write(st); err != nil {
		return err
	}
	_ = os.Remove(l.ScenePNG(id))
	return nil
}

// Resolve maps a requested target to a bus value: an exact scene id wins;
// "away"/on/true/1 = the away scene, off/false/0/camera = live, "toggle"
// flips (for MQTT and Home Assistant).
func (l *Library) Resolve(target string) string {
	st := l.Load()
	t := strings.ToLower(strings.TrimSpace(target))
	if _, ok := st.Scenes[t]; ok || t == "live" {
		return t
	}
	switch t {
	case "away", "on", "true", "1":
		return st.Away
	case "off", "false", "0", "camera":
		return "live"
	case "toggle":
		if st.Program != "live" {
			return "live"
		}
		return st.Away
	}
	return t
}

// SetAway nominates the away scene.
func (l *Library) SetAway(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	if _, ok := st.Scenes[id]; !ok {
		return ErrUnknown
	}
	st.Away = id
	return l.write(st)
}

// SetFallback nominates the camera-failure scene.
func (l *Library) SetFallback(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.read()
	if _, ok := st.Scenes[id]; !ok {
		return ErrUnknown
	}
	st.Fallback = id
	if err := l.write(st); err != nil {
		return err
	}
	l.syncFallback(st)
	return nil
}

// BackgroundPath is the stored background's path, or "" for an unsafe name.
func (l *Library) BackgroundPath(name string) string {
	n := cleanBackground(name)
	if n == "" {
		return ""
	}
	return filepath.Join(l.BackgroundsDir(), n)
}

// Backgrounds lists the stored background images.
func (l *Library) Backgrounds() []string {
	l.ensureDirs()
	entries, _ := os.ReadDir(l.BackgroundsDir())
	out := []string{}
	for _, e := range entries {
		if cleanBackground(e.Name()) == e.Name() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}
