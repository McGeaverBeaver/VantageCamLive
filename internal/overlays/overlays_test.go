package overlays

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
	"github.com/McGeaverBeaver/VantageCamLive/internal/weather"
)

var noon = time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)

// script is a fake Sleep: it records each wait, runs the hook for that step
// (inspect files mid-loop) and stops the loop after the last one.
type script struct {
	waits []time.Duration
	hooks map[int]func()
	stop  int
}

func (s *script) sleep(ctx context.Context, d time.Duration) bool {
	s.waits = append(s.waits, d)
	if h := s.hooks[len(s.waits)]; h != nil {
		h()
	}
	return len(s.waits) < s.stop
}

func manager(t *testing.T) (*Manager, string) {
	dir := t.TempDir()
	get := func(string) string { return "" }
	return &Manager{
		Cfg:      configFrom(get),
		Files:    engine.Files{Dir: dir},
		Layout:   &layout.Store{JSONPath: filepath.Join(dir, "overlay_layout.json"), ShPath: filepath.Join(dir, "overlay_layout.sh"), Getenv: get},
		Sponsors: &sponsors.Store{Dir: dir, Now: func() time.Time { return noon }},
		Sun:      &sun.Resolver{Cfg: sun.Config{DayStartHour: 6, DayEndHour: 20, Source: "clock"}, Dir: dir, Now: func() time.Time { return noon }},
	}, dir
}

func addAd(t *testing.T, dir, slot, mode, name string, w, h int) {
	t.Helper()
	p := filepath.Join(dir, "ads", slot, mode, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := render.SavePNG(p, render.New(w, h, render.RGBA(255, 0, 0, 255))); err != nil {
		t.Fatal(err)
	}
}

func size(t *testing.T, path string) (int, int) {
	t.Helper()
	img, err := render.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return img.Bounds().Dx(), img.Bounds().Dy()
}

func TestConfigDefaults(t *testing.T) {
	c := configFrom(func(k string) string {
		return map[string]string{"TR_HIDE_SECONDS": "45", "WEATHER_ENABLED": "False"}[k]
	})
	if c.TLRotate != 30*time.Second || c.TRShow != 20*time.Second || c.TRHide != 45*time.Second ||
		c.ScaleTL != 500 || c.ScaleTR != 400 || c.AlertsInterval != 900*time.Second ||
		c.FlashOn != "0.7" || c.FlashOff != "0.3" || c.WeatherEnabled {
		t.Fatalf("%+v", c)
	}
}

func TestTLRotatesAndRecordsAirtime(t *testing.T) {
	m, dir := manager(t)
	addAd(t, dir, SlotTL, "DAY", "a.png", 200, 100)
	addAd(t, dir, SlotTL, "DAY", "b.png", 100, 100)
	addAd(t, dir, SlotTL, "NIGHT", "moon.png", 100, 100)
	s := &script{stop: 3, hooks: map[int]func(){}}
	var first []byte
	s.hooks[1] = func() { first, _ = os.ReadFile(m.Files.AdPNGTL()) }
	s.hooks[2] = func() {
		second, _ := os.ReadFile(m.Files.AdPNGTL())
		if string(first) == string(second) {
			t.Error("second sponsor did not replace the first")
		}
	}
	m.Sleep = s.sleep
	m.RunTL(context.Background())
	if len(s.waits) != 3 || s.waits[0] != 30*time.Second {
		t.Fatalf("waits %v", s.waits)
	}
	if w, h := size(t, m.Files.AdPNGTL()); w != 500 || h != 500 {
		t.Errorf("ad drawn at %dx%d, want the layout box", w, h)
	}
	st := m.Sponsors.Stats()
	if st[sponsors.Key(SlotTL, "DAY", "a.png")].Seconds != 30 || st[sponsors.Key(SlotTL, "DAY", "b.png")].Seconds != 30 {
		t.Errorf("airtime %+v", st)
	}
}

func TestTLFollowsLayoutSize(t *testing.T) {
	m, dir := manager(t)
	addAd(t, dir, SlotTL, "DAY", "a.png", 300, 100)
	l := m.Layout.Load()
	box := l["tl"]
	box.W, box.H = 320, 120
	l["tl"] = box
	if _, err := m.Layout.Save(l); err != nil {
		t.Fatal(err)
	}
	m.Sleep = (&script{stop: 1}).sleep
	m.RunTL(context.Background())
	if w, h := size(t, m.Files.AdPNGTL()); w != 320 || h != 120 {
		t.Errorf("%dx%d", w, h)
	}
	img, _ := render.Load(m.Files.AdPNGTL())
	// 300x100 contained in 320x120 -> 320x106, centred, top-aligned
	if _, _, _, a := img.At(160, 2).RGBA(); a == 0 {
		t.Error("top should be the logo")
	}
	if _, _, _, a := img.At(160, 115).RGBA(); a != 0 {
		t.Error("bottom should be transparent")
	}
}

func TestEmptySlotIsBlankedAndWaitsAMinute(t *testing.T) {
	m, _ := manager(t)
	s := &script{stop: 1}
	m.Sleep = s.sleep
	m.RunTL(context.Background())
	if s.waits[0] != time.Minute {
		t.Fatalf("waits %v", s.waits)
	}
	img, err := render.Load(m.Files.AdPNGTL())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := img.At(10, 10).RGBA(); a != 0 {
		t.Error("empty slot should be transparent")
	}
}

func TestTRShowsThenHides(t *testing.T) {
	m, dir := manager(t)
	addAd(t, dir, SlotTR, "DAY", "a.png", 50, 50)
	addAd(t, dir, SlotTR, "DAY", "b.png", 50, 50)
	alpha := func() uint32 {
		img, _ := render.Load(m.Files.AdPNGTR())
		_, _, _, a := img.At(200, 10).RGBA()
		return a
	}
	s := &script{stop: 4, hooks: map[int]func(){
		1: func() {
			if alpha() == 0 {
				t.Error("sponsor not shown")
			}
		},
		2: func() {
			if alpha() != 0 {
				t.Error("sponsor not hidden")
			}
		},
	}}
	m.Sleep = s.sleep
	m.RunTR(context.Background())
	want := []time.Duration{20 * time.Second, 300 * time.Second, 20 * time.Second, 300 * time.Second}
	for i := range want {
		if s.waits[i] != want[i] {
			t.Fatalf("waits %v", s.waits)
		}
	}
	st := m.Sponsors.Stats()
	if st[sponsors.Key(SlotTR, "DAY", "a.png")].Seconds != 20 || st[sponsors.Key(SlotTR, "DAY", "b.png")].Seconds != 20 {
		t.Errorf("both should air once: %+v", st)
	}
}

func TestNightSponsorsAtNight(t *testing.T) {
	m, dir := manager(t)
	late := time.Date(2026, 12, 3, 23, 0, 0, 0, time.Local)
	m.Sun.Now = func() time.Time { return late }
	addAd(t, dir, SlotTL, "DAY", "sun.png", 10, 10)
	addAd(t, dir, SlotTL, "NIGHT", "moon.png", 10, 10)
	m.Sleep = (&script{stop: 2}).sleep
	m.RunTL(context.Background())
	st := m.Sponsors.Stats()
	if _, ok := st[sponsors.Key(SlotTL, "NIGHT", "moon.png")]; !ok || len(st) != 1 {
		t.Errorf("%+v", st)
	}
}

const nwsWarning = `{"features":[{"properties":{"event":"Tornado Warning","severity":"Extreme","onset":"2026-12-03T11:30:00-05:00"}}]}`
const nwsNone = `{"features":[]}`

func TestWeatherFlashPlaylistAndBack(t *testing.T) {
	m, _ := manager(t)
	body := nwsWarning
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nws" {
			w.Write([]byte(body))
			return
		}
		w.WriteHeader(500) // forecast down: alerts alone still refresh
	}))
	defer srv.Close()
	m.Weather = &weather.Service{Cfg: weather.Config{Lat: 40.7, Lon: -74.0}, IconDir: t.TempDir(),
		ForecastURL: srv.URL + "/forecast", NWSURL: srv.URL + "/nws", ECURL: srv.URL + "/ec"}
	if !m.RefreshWeather(context.Background()) {
		t.Fatal("tornado warning should flash")
	}
	list, _ := os.ReadFile(m.Files.WeatherList())
	if !strings.Contains(string(list), "weather_combined_flash.png") || !strings.Contains(string(list), "duration 0.7") {
		t.Fatalf("playlist %s", list)
	}
	if meta, _ := os.ReadFile(m.WeatherMeta()); !strings.Contains(string(meta), "needs_flash=1") {
		t.Fatalf("meta %s", meta)
	}
	body = nwsNone
	// No alerts and no forecast: both failed, keep the overlay (still flashing)
	if !m.RefreshWeather(context.Background()) {
		t.Error("a failed refresh should keep the previous state")
	}
	// Warning over, forecast back: still list, flash frame becomes the normal one
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/forecast" {
			w.Write([]byte(`{"current":{"temperature_2m":1,"weather_code":0,"is_day":1},"daily":{}}`))
			return
		}
		w.Write([]byte(nwsNone))
	})
	if m.RefreshWeather(context.Background()) {
		t.Fatal("should stop flashing")
	}
	list, _ = os.ReadFile(m.Files.WeatherList())
	if strings.Contains(string(list), "flash") {
		t.Fatalf("playlist still flashes: %s", list)
	}
	a, _ := os.ReadFile(m.Files.WeatherPNG())
	b, _ := os.ReadFile(m.WeatherFlashPNG())
	if string(a) != string(b) {
		t.Error("flash frame should be overwritten with the normal frame, not deleted")
	}
}

func TestWeatherLoopIntervals(t *testing.T) {
	m, _ := manager(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nws" {
			w.Write([]byte(nwsWarning))
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	icons := t.TempDir()
	for i := 0; i < 6; i++ { // already downloaded: no GitHub call
		os.WriteFile(filepath.Join(icons, string(rune('a'+i))+".png"), []byte("x"), 0o644)
	}
	m.Weather = &weather.Service{Cfg: weather.Config{Lat: 40.7, Lon: -74.0}, IconDir: icons,
		ForecastURL: srv.URL + "/forecast", NWSURL: srv.URL + "/nws", ECURL: srv.URL + "/ec"}
	s := &script{stop: 2}
	m.Sleep = s.sleep
	m.RunWeather(context.Background())
	if len(s.waits) != 2 || s.waits[0] != 5*time.Second || s.waits[1] != time.Minute {
		t.Fatalf("waits %v (want 5s boot delay, then 60s while flashing)", s.waits)
	}
}

func TestSunSwitchRecordsEvent(t *testing.T) {
	m, _ := manager(t)
	m.Sun.Cfg.Source = "sun" // no lat/lon: resolves by the clock and writes day_night
	clock := noon
	m.Sun.Now = func() time.Time { return clock }
	var events []string
	m.Event = func(typ, msg, level string) { events = append(events, typ+": "+msg) }
	s := &script{stop: 3, hooks: map[int]func(){1: func() { clock = clock.Add(9 * time.Hour) }}}
	m.Sleep = s.sleep
	m.RunSun(context.Background())
	if len(events) != 1 || events[0] != "sponsor: Switched to NIGHT sponsors (solar)" {
		t.Fatalf("events %v", events)
	}
	if got, _ := os.ReadFile(m.Sun.ModeFile()); strings.TrimSpace(string(got)) != "NIGHT" {
		t.Errorf("day_night = %q", got)
	}
}
