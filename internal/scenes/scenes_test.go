package scenes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

func newLib(t *testing.T) *Library {
	t.Helper()
	return &Library{Dir: t.TempDir(), Location: "Lake Simcoe",
		Now: func() time.Time { return time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC) }}
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	x, err1 := os.ReadFile(a)
	y, err2 := os.ReadFile(b)
	if err1 != nil || err2 != nil {
		t.Fatalf("read %s / %s: %v %v", a, b, err1, err2)
	}
	return string(x) == string(y)
}

func TestInitWritesDefaultsLayerAndFallback(t *testing.T) {
	l := newLib(t)
	st, err := l.Init()
	if err != nil {
		t.Fatal(err)
	}
	if st.Program != "live" || st.Fallback != FallbackID || st.Away != AwayID || len(st.Scenes) != 3 {
		t.Fatalf("state = %+v", st)
	}
	for _, p := range []string{l.StoreFile(), l.ClearPNG(), l.LayerPNG(), l.LayerList(), l.FallbackPNG(),
		l.ScenePNG("technical"), l.ScenePNG("away"), l.ScenePNG("closed")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing %s", p)
		}
	}
	if !sameFile(t, l.LayerPNG(), l.ClearPNG()) {
		t.Error("live program should put the clear frame on the layer")
	}
	if !sameFile(t, l.FallbackPNG(), l.ScenePNG("technical")) {
		t.Error("fallback.png should be the technical card")
	}
	list, _ := os.ReadFile(l.LayerList())
	if !strings.Contains(string(list), "duration 1\n") || strings.Count(string(list), "file '") != 2 {
		t.Errorf("playlist = %q", list)
	}
	img, err := render.Load(l.ScenePNG("away"))
	if err != nil || img.Bounds().Dx() != CanvasW || img.Bounds().Dy() != CanvasH {
		t.Fatalf("scene png: %v %v", err, img)
	}
}

func TestTakeSwapsLayerAndBuses(t *testing.T) {
	l := newLib(t)
	if _, err := l.Init(); err != nil {
		t.Fatal(err)
	}
	v := l.View()
	if v.Preview != "away" || v.OnAir != "camera" {
		t.Fatalf("initial view %+v", v)
	}
	ok, msg, v := l.Take("away")
	if !ok || msg != "'Away' is on air." || v.Program != "away" || v.Preview != "live" || v.OnAir != "scene" {
		t.Fatalf("take away: %v %q %+v", ok, msg, v)
	}
	if !sameFile(t, l.LayerPNG(), l.ScenePNG("away")) {
		t.Error("layer should be the away card")
	}
	if b, _ := os.ReadFile(l.ProgramFile()); string(b) != "away" {
		t.Errorf("program_state = %q", b)
	}
	if ok, _, _ := l.Take("nope"); ok {
		t.Error("unknown scene should fail")
	}
	ok, msg, _ = l.Take("live")
	if !ok || msg != "Camera is on air." || !sameFile(t, l.LayerPNG(), l.ClearPNG()) {
		t.Fatalf("take live: %v %q", ok, msg)
	}
	// Init keeps the stored program on air after a restart
	l.Take("closed")
	l2 := &Library{Dir: l.Dir}
	if st, _ := l2.Init(); st.Program != "closed" || !sameFile(t, l.LayerPNG(), l.ScenePNG("closed")) {
		t.Fatalf("restart lost the program: %+v", st.Program)
	}
}

func TestResolveAliases(t *testing.T) {
	l := newLib(t)
	l.Init()
	cases := map[string]string{"closed": "closed", "LIVE": "live", "on": "away", "1": "away", "off": "live",
		"camera": "live", "toggle": "away", "away": "away", "mystery": "mystery"}
	for in, want := range cases {
		if got := l.Resolve(in); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
		}
	}
	l.SetAway("closed")
	if got := l.Resolve("on"); got != "closed" {
		t.Errorf("away alias should follow the nominated scene, got %q", got)
	}
	l.Take("closed")
	if got := l.Resolve("toggle"); got != "live" {
		t.Errorf("toggle while away = %q", got)
	}
}

func TestSaveRerendersOnAirAndFallback(t *testing.T) {
	l := newLib(t)
	l.Init()
	l.Take("away")
	before, _ := os.ReadFile(l.LayerPNG())
	sc, err := l.Save("away", map[string]any{"headline": "Gone Fishing"})
	if err != nil || sc.Headline != "Gone Fishing" || sc.Name != "Away" || sc.BGColor != "#0d1b2a" {
		t.Fatalf("save: %v %+v", err, sc)
	}
	after, _ := os.ReadFile(l.LayerPNG())
	if string(before) == string(after) || !sameFile(t, l.LayerPNG(), l.ScenePNG("away")) {
		t.Error("on-air layer should show the edited card")
	}
	fbBefore, _ := os.ReadFile(l.FallbackPNG())
	l.Save("technical", map[string]any{"subtitle": "Camera rebooting"})
	fbAfter, _ := os.ReadFile(l.FallbackPNG())
	if string(fbBefore) == string(fbAfter) {
		t.Error("fallback.png should follow edits to the fallback scene")
	}
	if _, err := l.Save("Bad Id!", nil); err == nil {
		t.Error("bad id accepted")
	}
	if _, err := l.Save("NEW-one", map[string]any{"name": "Storm"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := l.Load().Scenes["new-one"]; !ok {
		t.Error("id should be lower-cased")
	}
}

func TestDeleteRules(t *testing.T) {
	l := newLib(t)
	l.Init()
	l.Take("closed")
	if err := l.Delete("closed"); err == nil {
		t.Error("deleted the on-air scene")
	}
	if err := l.Delete("ghost"); err != ErrUnknown {
		t.Errorf("unknown: %v", err)
	}
	l.Take("live")
	if err := l.Delete("technical"); err != nil {
		t.Fatal(err)
	}
	st := l.Load()
	if st.Fallback != "away" {
		t.Errorf("fallback should move to the first remaining scene, got %q", st.Fallback)
	}
	if _, err := os.Stat(l.ScenePNG("technical")); !os.IsNotExist(err) {
		t.Error("card png left behind")
	}
	l.Delete("closed")
	if err := l.Delete("away"); err == nil {
		t.Error("deleted the last scene")
	}
}

func TestSanitize(t *testing.T) {
	sc := Sanitize(map[string]any{
		"name": "  ", "headline": strings.Repeat("x", 200), "subtitle": "a\nb",
		"bg_color": "red", "text_color": "#ABCDEF", "background": "../../etc/passwd",
		"show_location": 0.0, "show_clock": "yes",
	}, nil)
	if sc.Name != "New Scene" || len(sc.Headline) != 80 || sc.Subtitle != "a b" || sc.BGColor != "#12121e" ||
		sc.TextColor != "#ABCDEF" || sc.Background != "" || sc.ShowLocation || !sc.ShowClock {
		t.Fatalf("%+v", sc)
	}
	if got := Sanitize(map[string]any{"background": `C:\pics\dock.JPG`}, nil).Background; got != "dock.JPG" {
		t.Errorf("background = %q", got)
	}
	if got := Sanitize(map[string]any{"background": ".hidden.png"}, nil).Background; got != "" {
		t.Errorf("hidden file accepted: %q", got)
	}
}

// scenes.json written by the Python version loads unchanged, and broken
// references are repaired.
func TestReadsPythonStore(t *testing.T) {
	l := newLib(t)
	py := `{"scenes": {"storm": {"name": "Storm", "headline": "Storm Watch", "subtitle": "", "bg_color": "#000000",
	"text_color": "#ffffff", "accent_color": "#ff0000", "background": "", "show_location": false, "show_clock": true},
	"BAD ID": {"name": "x"}}, "program": "gone", "fallback_scene": "storm", "away_scene": "missing", "preview": "storm"}`
	os.WriteFile(l.StoreFile(), []byte(py), 0o644)
	st := l.Load()
	if len(st.Scenes) != 1 || st.Scenes["storm"].Headline != "Storm Watch" || st.Scenes["storm"].ShowLocation {
		t.Fatalf("scenes %+v", st.Scenes)
	}
	if st.Program != "live" || st.Fallback != "storm" || st.Away != "storm" || st.Preview == nil || *st.Preview != "storm" {
		t.Fatalf("refs %+v", st)
	}
	// What Go writes back is readable as plain JSON with the Python keys
	l.Init()
	var back map[string]any
	data, _ := os.ReadFile(l.StoreFile())
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"scenes", "program", "fallback_scene", "away_scene", "preview"} {
		if _, ok := back[k]; !ok {
			t.Errorf("key %q missing", k)
		}
	}
}

func TestBackgroundsAndRender(t *testing.T) {
	l := newLib(t)
	l.Init()
	photo := render.New(40, 20, render.RGBA(200, 30, 30, 255))
	render.SavePNG(filepath.Join(l.BackgroundsDir(), "dock.png"), photo)
	os.WriteFile(filepath.Join(l.BackgroundsDir(), "notes.txt"), []byte("x"), 0o644)
	if got := l.Backgrounds(); len(got) != 1 || got[0] != "dock.png" {
		t.Fatalf("backgrounds %v", got)
	}
	if l.BackgroundPath("../x.png") != filepath.Join(l.BackgroundsDir(), "x.png") || l.BackgroundPath("a.exe") != "" {
		t.Error("BackgroundPath not confined")
	}
	img := l.Render(Scene{Name: "P", Headline: "Hi", BGColor: "#000000", Background: "dock.png"}, 320, 180)
	// the dimmed photo shows through in a corner: red channel well above black
	if c := img.NRGBAAt(2, 2); c.R < 60 || c.A != 255 {
		t.Errorf("corner pixel %+v", c)
	}
}
