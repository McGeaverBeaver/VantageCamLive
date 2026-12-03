// Package sun resolves DAY / NIGHT from real sunrise and sunset at the
// camera's coordinates (Open-Meteo, cached per day in sun_times.json), with
// the fixed clock schedule as the fallback. Port of sun_times.py.
package sun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
)

// Config mirrors the environment variables sun_times.py read.
type Config struct {
	Lat, Lon      string // WEATHER_LAT / WEATHER_LON
	Timezone      string // WEATHER_TIMEZONE
	OffsetMinutes int    // SUN_OFFSET_MINUTES: positive = a tighter day
	DayStartHour  int    // DAY_START_HOUR 6
	DayEndHour    int    // DAY_END_HOUR 20
	Source        string // DAY_NIGHT_MODE: sun | clock
}

// ConfigFromEnv reads the environment with the Python defaults.
func ConfigFromEnv() Config {
	num := func(k string, d int) int {
		if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil {
			return n
		}
		return d
	}
	str := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	return Config{
		Lat: str("WEATHER_LAT", "40.7128"), Lon: str("WEATHER_LON", "-74.0060"),
		Timezone:      str("WEATHER_TIMEZONE", "America/Toronto"),
		OffsetMinutes: num("SUN_OFFSET_MINUTES", 0),
		DayStartHour:  num("DAY_START_HOUR", 6), DayEndHour: num("DAY_END_HOUR", 20),
		Source: strings.ToLower(str("DAY_NIGHT_MODE", "sun")),
	}
}

// Times is one day's cached lookup (sun_times.json).
type Times struct {
	Date    string `json:"date"`
	Sunrise string `json:"sunrise"`
	Sunset  string `json:"sunset"`
}

// Resolver answers DAY or NIGHT.
type Resolver struct {
	Cfg     Config
	Dir     string // config dir: sun_times.json and day_night live here
	HTTP    *http.Client
	BaseURL string // Open-Meteo forecast endpoint (tests override)
	Now     func() time.Time
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ClockMode is the fixed-hours answer.
func (r *Resolver) ClockMode(now time.Time) string {
	if r.Cfg.DayStartHour <= now.Hour() && now.Hour() < r.Cfg.DayEndHour {
		return "DAY"
	}
	return "NIGHT"
}

func (r *Resolver) cacheFile() string { return filepath.Join(r.Dir, "sun_times.json") }

// ModeFile is where the resolved mode is written for the rotation loops.
func (r *Resolver) ModeFile() string { return filepath.Join(r.Dir, "day_night") }

// Cached returns the stored lookup (possibly another day's).
func (r *Resolver) Cached() Times {
	var t Times
	if data, err := os.ReadFile(r.cacheFile()); err == nil {
		_ = json.Unmarshal(data, &t)
	}
	return t
}

// Fetch returns sunrise and sunset for day (YYYY-MM-DD), from the cache when
// it already holds that day.
func (r *Resolver) Fetch(ctx context.Context, day string) (Times, error) {
	if c := r.Cached(); c.Date == day && c.Sunrise != "" && c.Sunset != "" {
		return c, nil
	}
	base := r.BaseURL
	if base == "" {
		base = "https://api.open-meteo.com/v1/forecast"
	}
	q := url.Values{"latitude": {r.Cfg.Lat}, "longitude": {r.Cfg.Lon}, "daily": {"sunrise,sunset"},
		"timezone": {r.Cfg.Timezone}, "start_date": {day}, "end_date": {day}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
	client := r.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Times{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return Times{}, fmt.Errorf("Open-Meteo: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Daily struct {
			Sunrise []string `json:"sunrise"`
			Sunset  []string `json:"sunset"`
		} `json:"daily"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return Times{}, err
	}
	if len(body.Daily.Sunrise) == 0 || len(body.Daily.Sunset) == 0 || body.Daily.Sunrise[0] == "" || body.Daily.Sunset[0] == "" {
		return Times{}, fmt.Errorf("Open-Meteo returned no sunrise/sunset")
	}
	t := Times{Date: day, Sunrise: body.Daily.Sunrise[0], Sunset: body.Daily.Sunset[0]}
	if data, err := json.Marshal(t); err == nil {
		tmp := r.cacheFile() + ".tmp"
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = atomicfile.Replace(tmp, r.cacheFile())
		}
	}
	return t, nil
}

// Open-Meteo gives local wall-clock times like 2026-06-21T05:36.
func parseLocal(s string, loc *time.Location) (time.Time, error) {
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// Resolve returns the mode and its source ("sun", or "clock" when the solar
// lookup failed).
func (r *Resolver) Resolve(ctx context.Context) (mode, source string) {
	now := r.now()
	t, err := r.Fetch(ctx, now.Format("2006-01-02"))
	if err == nil {
		rise, err1 := parseLocal(t.Sunrise, now.Location())
		set, err2 := parseLocal(t.Sunset, now.Location())
		if err1 == nil && err2 == nil {
			shift := time.Duration(r.Cfg.OffsetMinutes) * time.Minute
			start, end := rise.Add(shift), set.Add(-shift)
			// Polar edge case: an inverted window is all-day DAY or NIGHT
			if !end.After(start) {
				if set.Sub(rise) > 12*time.Hour {
					return "DAY", "sun"
				}
				return "NIGHT", "sun"
			}
			if !now.Before(start) && now.Before(end) {
				return "DAY", "sun"
			}
			return "NIGHT", "sun"
		}
	}
	return r.ClockMode(now), "clock"
}

// WriteMode resolves and stores the mode in the day_night file.
func (r *Resolver) WriteMode(ctx context.Context) (mode, source string) {
	mode, source = r.Resolve(ctx)
	tmp := r.ModeFile() + ".tmp"
	if os.WriteFile(tmp, []byte(mode), 0o644) == nil {
		_ = atomicfile.Replace(tmp, r.ModeFile())
	}
	return mode, source
}

// Mode is the cheap answer for hot loops: the day_night file in "sun" mode
// (when fresh), else the clock.
func (r *Resolver) Mode() string {
	if r.Cfg.Source == "sun" {
		if data, err := os.ReadFile(r.ModeFile()); err == nil {
			if m := strings.TrimSpace(string(data)); m == "DAY" || m == "NIGHT" {
				return m
			}
		}
	}
	return r.ClockMode(r.now())
}
