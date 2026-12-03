package weather

import (
	"context"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

const forecastJSON = `{"current":{"time":"2026-12-03T14:15","temperature_2m":-3.4,"relative_humidity_2m":85,
"apparent_temperature":-9.1,"weather_code":71,"surface_pressure":1012.6,"wind_speed_10m":22.3,
"wind_direction_10m":290,"is_day":1,"visibility":2400.0,"precipitation":0.4},
"hourly":{"time":["2026-12-03T13:00","2026-12-03T14:00"],"precipitation_probability":[null,65]},
"daily":{"temperature_2m_max":[-1.2],"temperature_2m_min":[-8.6]}}`

const nwsJSON = `{"features":[
{"properties":{"event":"Winter Storm Warning","severity":"Severe","onset":"2026-12-03T10:00:00-05:00"}},
{"properties":{"event":"Tornado Warning","severity":"Extreme","onset":"2026-12-03T11:30:00-05:00"}}]}`

func fakeServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/forecast":
			w.Write([]byte(forecastJSON))
		case "/nws":
			if r.URL.Query().Get("point") != "40.7128,-74.006" {
				t.Errorf("point %s", r.URL.RawQuery)
			}
			w.Write([]byte(nwsJSON))
		case "/ec":
			w.Write([]byte(`{"type":"FeatureCollection","features":[
{"properties":{"alert_type":"warning","status_en":"active","alert_name_en":"SNOWFALL WARNING","feature_name_en":"City of Ottawa",
 "risk_colour_en":"Yellow","publication_datetime":"2026-12-03T15:23:00Z"},
 "geometry":{"type":"Polygon","coordinates":[[[-76,45],[-75,45],[-75,46],[-76,46],[-76,45]]]}},
{"properties":{"alert_type":"warning","alert_name_en":"far away"},
 "geometry":{"type":"Polygon","coordinates":[[[-70,40],[-69,40],[-69,41],[-70,40]]]}},
{"properties":{"alert_type":"statement","status_en":"ended","alert_name_en":"over"},
 "geometry":{"type":"Polygon","coordinates":[[[-76,45],[-75,45],[-75,46],[-76,46],[-76,45]]]}}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func service(t *testing.T, srv *httptest.Server) *Service {
	return &Service{Cfg: Config{Lat: 40.7128, Lon: -74.006, Location: "Lake Muskoka", Timezone: "America/Toronto", Heading: 90},
		IconDir: t.TempDir(), ForecastURL: srv.URL + "/forecast", NWSURL: srv.URL + "/nws", ECURL: srv.URL + "/ec",
		Now: func() time.Time { return time.Date(2026, 12, 3, 14, 20, 0, 0, time.Local) }}
}

func TestCombinedWithFlashingWarning(t *testing.T) {
	s := service(t, fakeServer(t))
	c, ok := s.Combine(context.Background())
	if !ok || !c.NeedsFlash || c.Flash == nil || c.Statement || c.Height != 500 {
		t.Fatalf("%+v", c)
	}
	if c.Meta() != "height=500\nalert_height=150\nneeds_flash=1\nis_statement=0\n" {
		t.Fatal(c.Meta())
	}
	// Header bar, then the orange and the (flashing) red row
	at := func(img image.Image, x, y int) color.RGBA { return color.RGBAModel.Convert(img.At(x, y)).(color.RGBA) }
	if got := at(c.Normal, 5, 80); got != (color.RGBA{255, 120, 0, 255}) {
		t.Fatalf("orange row %v", got)
	}
	if got := at(c.Normal, 5, 130); got != (color.RGBA{220, 38, 38, 255}) {
		t.Fatalf("red row %v", got)
	}
	if got := at(c.Flash, 5, 130); got != (color.RGBA{80, 15, 15, 255}) {
		t.Fatalf("red row off-frame %v", got)
	}
	if out := os.Getenv("VCL_RENDER_OUT"); out != "" {
		render.SavePNG(filepath.Join(out, "go_combined.png"), c.Normal)
		render.SavePNG(filepath.Join(out, "go_combined_flash.png"), c.Flash)
		s.Fallback(filepath.Join(out, "go_fallback.png"), 1280, 720, "")
	}
}

func TestCardText(t *testing.T) {
	s := service(t, fakeServer(t))
	f, err := s.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pyNum(f, "wind_speed_10m", 0, false) != "22.3" || pyNum(f, "relative_humidity_2m", 0, true) != "85" {
		t.Fatal("number formatting")
	}
	if s.drawCard(f, 900, 350) == nil {
		t.Fatal("no card")
	}
}

func TestBothFetchesFailedKeepsOverlay(t *testing.T) {
	s := service(t, fakeServer(t))
	s.ForecastURL, s.NWSURL = "http://127.0.0.1:1/x", "http://127.0.0.1:1/y"
	if _, ok := s.Combine(context.Background()); ok {
		t.Fatal("should keep the previous overlay")
	}
}

func TestECAlerts(t *testing.T) {
	s := service(t, fakeServer(t))
	s.Cfg.Lat, s.Cfg.Lon = 45.42, -75.69
	if s.Cfg.Country() != "CA" {
		t.Fatal("Ottawa is in Canada")
	}
	got := s.Alerts(context.Background())
	if len(got) != 1 || got[0].Title != "SNOWFALL WARNING, CITY OF OTTAWA" || got[0].Color != "yellow" || got[0].Type != "WARNING" {
		t.Fatalf("%+v", got)
	}
	img, flash, _ := AlertLayer(got, 900, 150, false)
	if flash || img == nil {
		t.Fatal("yellow warnings do not flash")
	}
}

func TestCountry(t *testing.T) {
	cases := map[[2]float64]string{
		{43.65, -79.38}:  "CA", // Toronto
		{42.89, -78.88}:  "US", // Buffalo
		{44.64, -63.57}:  "CA", // Halifax
		{42.36, -71.06}:  "US", // Boston
		{48.43, -123.37}: "CA", // Victoria
		{48.38, -89.25}:  "CA", // Thunder Bay
		{44.48, -73.21}:  "US", // Burlington
	}
	for ll, want := range cases {
		if got := (Config{Lat: ll[0], Lon: ll[1]}).Country(); got != want {
			t.Errorf("%v: %s, want %s", ll, got, want)
		}
	}
	if (Config{Lat: 43.65, Lon: -79.38, AlertCountry: "us"}).Country() != "US" {
		t.Error("override")
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]string{
		"RED WARNING - RAINFALL":      "WARNING/extreme/red",
		"RED FLAG WARNING":            "WARNING/moderate/orange",
		"REDUCED VISIBILITY ADVISORY": "ADVISORY/minor/yellow",
		"SPECIAL WEATHER STATEMENT":   "STATEMENT/low/grey",
		"TORNADO WATCH":               "WATCH/extreme/red",
		"WINTER STORM WATCH":          "WATCH/moderate/orange",
		"FROST WATCH":                 "WATCH/minor/yellow",
		"YELLOW WARNING - SNOWFALL":   "WARNING/minor/yellow",
		"WINTER STORM WARNING ENDED":  "ENDED/low/grey",
		"GALE WARNING":                "WARNING/moderate/orange",
	}
	for title, want := range cases {
		a, b, c := Classify(title)
		if got := a + "/" + b + "/" + c; got != want {
			t.Errorf("%s: %s, want %s", title, got, want)
		}
	}
	if pyTitle("SNOWFALL WARNING o'neil 2nd") != "Snowfall Warning O'Neil 2Nd" {
		t.Error(pyTitle("SNOWFALL WARNING o'neil 2nd"))
	}
	if !strings.HasPrefix(zoneName(time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("", -5*3600))), "UTC-05:00") {
		t.Error("zone")
	}
}

func TestHeading(t *testing.T) {
	for in, want := range map[string]float64{"": 90, "sw": 225, " 30 ": 30, "bogus": 90} {
		if ParseHeading(in) != want {
			t.Errorf("%q", in)
		}
	}
}
