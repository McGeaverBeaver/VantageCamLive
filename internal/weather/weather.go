// Package weather draws the weather card with stacked alert banners (the
// bottom-right overlay), the built-in BRB card, and downloads the weather
// icon set. Port of weather.py (Pillow -> internal/render).
package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/vector"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
)

// Config mirrors weather.py's environment variables.
type Config struct {
	Lat, Lon      float64 // WEATHER_LAT / WEATHER_LON
	Location      string  // WEATHER_LOCATION
	Timezone      string  // WEATHER_TIMEZONE
	Heading       float64 // CAMERA_HEADING (degrees or N/NE/...)
	AlertCountry  string  // ALERT_COUNTRY override (CA/US)
	Debug         bool    // WEATHER_DEBUG
	LocationIsSet bool    // WEATHER_LOCATION was given (BRB card shows it)
}

// ConfigFromEnv reads the environment with weather.py's defaults.
func ConfigFromEnv() Config {
	f := func(k string, d float64) float64 {
		if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(k)), 64); err == nil {
			return v
		}
		return d
	}
	loc := os.Getenv("WEATHER_LOCATION")
	c := Config{Lat: f("WEATHER_LAT", 40.7128), Lon: f("WEATHER_LON", -74.0060), Location: loc,
		Timezone: os.Getenv("WEATHER_TIMEZONE"), Heading: ParseHeading(os.Getenv("CAMERA_HEADING")),
		AlertCountry: os.Getenv("ALERT_COUNTRY"), Debug: strings.ToLower(os.Getenv("WEATHER_DEBUG")) == "true",
		LocationIsSet: loc != ""}
	if c.Location == "" {
		c.Location = "My City"
	}
	if c.Timezone == "" {
		c.Timezone = "America/Toronto"
	}
	return c
}

// ParseHeading accepts degrees or a compass point (default E = 90).
func ParseHeading(v string) float64 {
	v = strings.ToUpper(strings.TrimSpace(v))
	if v == "" {
		return 90
	}
	points := map[string]float64{"N": 0, "NE": 45, "E": 90, "SE": 135, "S": 180, "SW": 225, "W": 270, "NW": 315}
	if d, ok := points[v]; ok {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil {
		return float64(n)
	}
	return 90
}

// Service fetches and draws.
type Service struct {
	Cfg     Config
	IconDir string // weather_icons
	HTTP    *http.Client
	Logf    func(string)
	Now     func() time.Time
	// Endpoints (tests override)
	ForecastURL, NWSURL, ECURL string

	iconMu sync.Mutex
	icons  map[string]image.Image
}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logf(format string, a ...any) {
	if s.Logf != nil {
		s.Logf(fmt.Sprintf(format, a...))
	}
}

func (s *Service) debugf(format string, a ...any) {
	if s.Cfg.Debug {
		s.logf(format, a...)
	}
}

// IconFile maps a WMO weather code to an icon of the basmilius set.
func IconFile(code int, day bool) string {
	pick := func(d, n string) string {
		if day {
			return d
		}
		return n
	}
	switch code {
	case 0:
		return pick("clear-day.png", "clear-night.png")
	case 1, 2:
		return pick("partly-cloudy-day.png", "partly-cloudy-night.png")
	case 3:
		return "cloudy.png"
	case 45, 48:
		return "fog.png"
	case 51, 53, 55, 61, 63, 65, 80, 81, 82:
		return "rain.png"
	case 56, 57, 66, 67:
		return "sleet.png"
	case 71, 73, 75, 77, 85, 86:
		return "snow.png"
	case 95, 96, 99:
		return "thunderstorm.png"
	}
	return "cloudy.png"
}

// Describe names a WMO weather code.
func Describe(code int) string {
	switch code {
	case 0:
		return "Clear Sky"
	case 1, 2, 3:
		return "Partly Cloudy"
	case 45, 48:
		return "Foggy"
	case 51, 53, 55, 56, 57:
		return "Drizzle"
	case 61, 63, 65, 66, 67, 80, 81, 82:
		return "Rain"
	case 71, 73, 75, 77, 85, 86:
		return "Snow"
	case 95, 96, 99:
		return "Thunderstorm"
	}
	return "Unknown"
}

// Forecast is the part of Open-Meteo's answer the card shows. Numbers keep
// their JSON text so the card prints them as the Python version did.
type Forecast struct {
	Current map[string]json.Number `json:"current"`
	CurTime string
	Hourly  struct {
		Time   []string       `json:"time"`
		Precip []*json.Number `json:"precipitation_probability"`
	} `json:"hourly"`
	Daily struct {
		Max []float64 `json:"temperature_2m_max"`
		Min []float64 `json:"temperature_2m_min"`
	} `json:"daily"`
}

// Fetch asks Open-Meteo for current conditions.
func (s *Service) Fetch(ctx context.Context) (*Forecast, error) {
	base := s.ForecastURL
	if base == "" {
		base = "https://api.open-meteo.com/v1/forecast"
	}
	q := url.Values{
		"latitude": {fmt.Sprint(s.Cfg.Lat)}, "longitude": {fmt.Sprint(s.Cfg.Lon)},
		"current": {"temperature_2m,relative_humidity_2m,apparent_temperature,weather_code,surface_pressure," +
			"wind_speed_10m,wind_direction_10m,is_day,visibility,precipitation"},
		"hourly": {"precipitation_probability"}, "daily": {"temperature_2m_max,temperature_2m_min"},
		"timezone": {s.Cfg.Timezone},
	}
	var raw struct {
		Current map[string]any `json:"current"`
		Forecast
	}
	if err := s.getJSON(ctx, base+"?"+q.Encode(), &raw); err != nil {
		return nil, err
	}
	f := raw.Forecast
	f.Current = map[string]json.Number{}
	for k, v := range raw.Current {
		switch x := v.(type) {
		case float64:
			f.Current[k] = json.Number(strconv.FormatFloat(x, 'f', -1, 64))
		case string:
			if k == "time" {
				f.CurTime = x
			}
		}
	}
	return &f, nil
}

func num(f *Forecast, k string, d float64) float64 {
	if v, ok := f.Current[k]; ok {
		if x, err := v.Float64(); err == nil {
			return x
		}
	}
	return d
}

// pyNum prints a number the way Python's str() does for JSON values: ints as
// ints, floats with at least one decimal.
func pyNum(f *Forecast, k string, d float64, isInt bool) string {
	x := num(f, k, d)
	if isInt && x == math.Trunc(x) {
		return strconv.FormatInt(int64(x), 10)
	}
	s := strconv.FormatFloat(x, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

var (
	white   = color.NRGBA{255, 255, 255, 255}
	black   = color.NRGBA{0, 0, 0, 255}
	hexGray = func(s string) color.NRGBA { c := render.Hex(s, color.RGBA{}); return color.NRGBA{c.R, c.G, c.B, 255} }
)

// windArrow is the arrow pointing where the wind blows, relative to the
// camera's heading.
func (s *Service) windArrow(deg float64, size int) image.Image {
	c := float64(size) / 2
	ci := float64(size / 2)
	m := math.Round(float64(size) * 0.15)
	sz := float64(size)
	pts := [][2]float64{{ci, m}, {sz - m, sz - m}, {ci, math.Trunc(sz * 0.62)}, {m, sz - m}}
	theta := (deg + 180 - s.Cfg.Heading) * math.Pi / 180 // clockwise on screen
	r := vector.NewRasterizer(size, size)
	for i, p := range pts {
		x := c + (p[0]-c)*math.Cos(theta) - (p[1]-c)*math.Sin(theta)
		y := c + (p[0]-c)*math.Sin(theta) + (p[1]-c)*math.Cos(theta)
		if i == 0 {
			r.MoveTo(float32(x), float32(y))
		} else {
			r.LineTo(float32(x), float32(y))
		}
	}
	r.ClosePath()
	img := render.New(size, size, nil)
	r.Draw(img, img.Bounds(), image.NewUniform(white), image.Point{})
	return img
}

func (s *Service) icon(code int, day bool, size int) image.Image {
	name := IconFile(code, day)
	key := fmt.Sprintf("%s/%d", name, size)
	s.iconMu.Lock()
	defer s.iconMu.Unlock()
	if s.icons == nil {
		s.icons = map[string]image.Image{}
	}
	if img, ok := s.icons[key]; ok {
		return img
	}
	var out image.Image
	if src, err := render.Load(filepath.Join(s.IconDir, name)); err == nil {
		out = render.Scale(src, size, size)
	}
	s.icons[key] = out
	return out
}

// Card draws the weather card (900 x 350 by default) or nil when the
// forecast could not be fetched.
func (s *Service) Card(ctx context.Context, w, h int) image.Image {
	f, err := s.Fetch(ctx)
	if err != nil {
		s.logf("[Right-Weather] Error: %v", err)
		return nil
	}
	return s.drawCard(f, w, h)
}

func (s *Service) drawCard(f *Forecast, w, h int) image.Image {
	temp := num(f, "temperature_2m", 0)
	windDeg := num(f, "wind_direction_10m", 0)
	code := int(num(f, "weather_code", 0))
	isDay := num(f, "is_day", 1) != 0
	dt, err := time.ParseInLocation("2006-01-02T15:04", f.CurTime, time.Local)
	if err != nil {
		dt = s.now()
	}
	dirs := []string{"N", "NE", "E", "SE", "S", "SW", "W", "NW"}
	windDir := dirs[int(math.RoundToEven(windDeg/45))%8]
	feel := num(f, "apparent_temperature", temp)
	press := num(f, "surface_pressure", 0)
	vis := num(f, "visibility", 10000) / 1000

	precip := "0"
	for i, t := range f.Hourly.Time {
		if ht, err := time.Parse("2006-01-02T15:04", t); err == nil && ht.Hour() == dt.Hour() {
			if i < len(f.Hourly.Precip) && f.Hourly.Precip[i] != nil {
				precip = f.Hourly.Precip[i].String()
			}
			break
		}
	}
	high, low := temp, temp
	if len(f.Daily.Max) > 0 {
		high = f.Daily.Max[0]
	}
	if len(f.Daily.Min) > 0 {
		low = f.Daily.Min[0]
	}
	s.debugf("[Right-Weather] Temp=%vC | Rain=%s%% | Vis=%.1fkm | Heading=%v", temp, precip, vis, s.Cfg.Heading)

	img := render.New(w, h, color.NRGBA{0, 0, 0, 180})
	huge, large, med, head := render.Face(110), render.Face(40), render.Face(26), render.Face(28)

	// Location, then the update time right after it: the right edge is what
	// YouTube's 9:16 phone crop cuts off.
	location := strings.ToUpper(s.Cfg.Location)
	updated := "UPDATED: " + dt.Format("15:04")
	render.Text(img, head, 30, 20, location, hexGray("#CCCCCC"))
	updX := 30 + render.Width(head, location) + 36
	if updX+render.Width(head, updated) > float64(w)-30 {
		updX = max(30, float64(w)-30-render.Width(head, updated))
	}
	render.Text(img, head, updX, 20, updated, hexGray("#9DA7B3"))
	render.Text(img, huge, 30, 70, fmt.Sprintf("%.1f°", temp), white)
	render.Text(img, large, 35, 195, Describe(code), hexGray("#E6E6E6"))
	if ic := s.icon(code, isDay, 160); ic != nil {
		render.PastePIL(img, ic, 300, 40)
	}
	render.Text(img, large, 520, 80, fmt.Sprintf("H:%.0f° L:%.0f°", high, low), hexGray("#DDDDDD"))
	render.Text(img, large, 520, 130, fmt.Sprintf("Feels: %.0f°", feel), hexGray("#DDDDDD"))
	render.Text(img, large, 520, 180, "Rain: "+precip+"%", hexGray("#AACCFF"))
	render.PastePIL(img, s.windArrow(windDeg, 45), 30, 270)
	line := fmt.Sprintf("%skm/h %s   %s%%   %dhPa   Vis:%.1fkm", pyNum(f, "wind_speed_10m", 0, false), windDir,
		pyNum(f, "relative_humidity_2m", 0, true), int(press), vis)
	render.Text(img, med, 90, 280, line, hexGray("#EEEEEE"))
	return img
}
