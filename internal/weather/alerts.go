package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Alert is one active weather alert.
type Alert struct {
	Title    string // upper case; "EVENT, REGION" when a region is known
	Color    string // red | orange | yellow | grey
	Issued   string // free text, may be empty
	Type     string // WARNING | WATCH | ADVISORY | STATEMENT | ENDED
	Severity string // extreme | moderate | minor | low
}

// caBorder approximates the Canada/US border: (lonMin, lonMax, latMin). A
// point is Canadian when it falls in a band at or above its latitude.
var caBorder = [][3]float64{
	{-141.0, -95.0, 49.0}, {-126.0, -122.5, 48.2}, {-95.0, -84.0, 48.0}, {-84.0, -80.0, 42.5},
	{-80.0, -78.5, 43.05}, {-78.5, -76.5, 43.5}, {-76.5, -74.5, 44.1}, {-74.5, -71.5, 45.0},
	{-71.5, -70.0, 45.2}, {-70.0, -67.0, 46.6}, {-67.0, -52.0, 43.3},
}

// Country is CA or US: ALERT_COUNTRY when set, else the border estimate.
func (c Config) Country() string {
	if o := strings.ToUpper(strings.TrimSpace(c.AlertCountry)); o == "CA" || o == "US" {
		return o
	}
	if c.Lat > 41 && c.Lat < 83 && c.Lon > -141 && c.Lon < -50 {
		for _, s := range caBorder {
			if s[0] <= c.Lon && c.Lon < s[1] && c.Lat >= s[2] {
				return "CA"
			}
		}
	}
	return "US"
}

var (
	reRed    = regexp.MustCompile(`\bRED\b`)
	reOrange = regexp.MustCompile(`\bORANGE\b`)
	reYellow = regexp.MustCompile(`\bYELLOW\b`)
	reGrey   = regexp.MustCompile(`\bGRE[YA]Y\b`)
)

// Classify derives type, severity and colour from an alert title: explicit
// colour words win, otherwise keywords decide.
func Classify(title string) (typ, severity, color string) {
	t := strings.ToUpper(title)
	if strings.Contains(t, "ENDED") || strings.Contains(t, "END OF") {
		return "ENDED", "low", "grey"
	}
	switch {
	case strings.Contains(t, "WATCH"):
		typ = "WATCH"
	case strings.Contains(t, "STATEMENT"):
		typ = "STATEMENT"
	case strings.Contains(t, "ADVISORY"):
		typ = "ADVISORY"
	default:
		typ = "WARNING"
	}
	// "RED FLAG WARNING" is a routine fire-weather product, not an extreme alert
	switch {
	case reRed.MatchString(t) && !strings.Contains(t, "RED FLAG"):
		return typ, "extreme", "red"
	case reOrange.MatchString(t):
		return typ, "moderate", "orange"
	case reYellow.MatchString(t):
		return typ, "minor", "yellow"
	case reGrey.MatchString(t):
		return typ, "low", "grey"
	}
	switch typ {
	case "STATEMENT":
		return typ, "low", "grey"
	case "ADVISORY":
		return typ, "minor", "yellow"
	}
	for _, kw := range []string{"TORNADO", "SEVERE THUNDERSTORM", "HURRICANE", "BLIZZARD", "EXTREME COLD", "HEAT", "TSUNAMI"} {
		if strings.Contains(t, kw) {
			return typ, "extreme", "red"
		}
	}
	if typ == "WATCH" {
		for _, kw := range []string{"WINTER STORM", "SNOW SQUALL", "FLASH FLOOD"} {
			if strings.Contains(t, kw) {
				return typ, "moderate", "orange"
			}
		}
		return typ, "minor", "yellow"
	}
	return typ, "moderate", "orange"
}

func (s *Service) getJSON(ctx context.Context, u string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "VantageCamLive/3.0")
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, req.URL.Host)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Alerts fetches every active alert for the location (Environment Canada or
// the US National Weather Service). Errors count as "no alerts", as before.
func (s *Service) Alerts(ctx context.Context) []Alert {
	var (
		out []Alert
		err error
	)
	if s.Cfg.Country() == "CA" {
		out, err = s.ecAlerts(ctx)
	} else {
		out, err = s.nwsAlerts(ctx)
	}
	if err != nil {
		s.debugf("[Alerts] fetch failed: %v", err)
		return nil
	}
	return out
}

func (s *Service) nwsAlerts(ctx context.Context) ([]Alert, error) {
	base := s.NWSURL
	if base == "" {
		base = "https://api.weather.gov/alerts/active"
	}
	var data struct {
		Features []struct {
			Properties struct {
				Event    string `json:"event"`
				Severity string `json:"severity"`
				Onset    string `json:"onset"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := s.getJSON(ctx, base+"?point="+fmt.Sprintf("%g,%g", s.Cfg.Lat, s.Cfg.Lon), &data); err != nil {
		return nil, err
	}
	var out []Alert
	for _, f := range data.Features {
		p := f.Properties
		title := p.Event
		if title == "" {
			title = "WEATHER ALERT"
		}
		title = strings.ToUpper(title)
		sev := p.Severity
		if sev == "" {
			sev = "Severe"
		}
		typ, severity, color := Classify(title)
		switch {
		case sev == "Extreme":
			color, severity = "red", "extreme"
		case sev == "Severe" && color != "red":
			color, severity = "orange", "moderate"
		}
		issued := ""
		if t, err := time.Parse(time.RFC3339, p.Onset); err == nil {
			issued = "Issued: " + t.Format("03:04 PM ") + zoneName(t) + t.Format(" Monday")
		}
		out = append(out, Alert{Title: title, Color: color, Issued: issued, Type: typ, Severity: severity})
	}
	return out, nil
}

// zoneName matches Python's %Z for a fixed offset: UTC or UTC-05:00.
func zoneName(t time.Time) string {
	_, off := t.Zone()
	if off == 0 {
		return "UTC"
	}
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, off/3600, off%3600/60)
}

var ecColour = map[string][2]string{
	"red": {"red", "extreme"}, "orange": {"orange", "moderate"}, "yellow": {"yellow", "minor"},
	"grey": {"grey", "low"}, "gray": {"grey", "low"},
}

var ecTypes = map[string]bool{"advisory": true, "statement": true, "warning": true, "watch": true}

// ecAlerts reads Environment Canada's GeoMet WFS "Current-Alerts" layer (the
// source env_canada 0.19 uses) and keeps the polygons containing the camera.
func (s *Service) ecAlerts(ctx context.Context) ([]Alert, error) {
	base := s.ECURL
	if base == "" {
		base = "https://geo.weather.gc.ca/geomet"
	}
	lat, lon := s.Cfg.Lat, s.Cfg.Lon
	dLat := 50 / 111.0
	dLon := 50 / (111.0 * math.Cos(lat*math.Pi/180))
	q := url.Values{"SERVICE": {"WFS"}, "VERSION": {"2.0.0"}, "REQUEST": {"GetFeature"}, "TYPENAMES": {"Current-Alerts"},
		"outputFormat": {"application/json"},
		"BBOX":         {fmt.Sprintf("%.4f,%.4f,%.4f,%.4f,EPSG:4326", lat-dLat, lon-dLon, lat+dLat, lon+dLon)}}
	var data struct {
		Type     string `json:"type"`
		Features []struct {
			Properties map[string]any `json:"properties"`
			Geometry   struct {
				Type        string          `json:"type"`
				Coordinates json.RawMessage `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := s.getJSON(ctx, base+"?"+q.Encode(), &data); err != nil {
		return nil, err
	}
	if data.Type != "FeatureCollection" {
		return nil, fmt.Errorf("unexpected WFS response")
	}
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return strings.TrimSpace(v) }
	var out []Alert
	for _, f := range data.Features {
		if !inGeometry(lon, lat, f.Geometry.Type, f.Geometry.Coordinates) {
			continue
		}
		p := f.Properties
		if strings.ToLower(str(p, "status_en")) == "ended" || !ecTypes[strings.ToLower(str(p, "alert_type"))] {
			continue // ended notices are not active alerts
		}
		title := pyTitle(str(p, "alert_name_en"))
		if title == "" || strings.Contains(title, "No watches or warnings") {
			continue
		}
		display := title
		if area := str(p, "feature_name_en"); area != "" {
			display = title + ", " + area
		}
		typ, severity, color := Classify(display)
		if c, ok := ecColour[strings.ToLower(str(p, "risk_colour_en"))]; ok {
			color, severity = c[0], c[1]
		}
		out = append(out, Alert{Title: strings.ToUpper(display), Color: color, Issued: str(p, "publication_datetime"), Type: typ, Severity: severity})
	}
	return out, nil
}

// pyTitle is Python's str.title().
func pyTitle(s string) string {
	var b strings.Builder
	prev := false
	for _, r := range s {
		if unicode.IsLetter(r) {
			if prev {
				b.WriteRune(unicode.ToLower(r))
			} else {
				b.WriteRune(unicode.ToUpper(r))
			}
			prev = true
		} else {
			b.WriteRune(r)
			prev = false
		}
	}
	return b.String()
}

func inGeometry(lon, lat float64, typ string, raw json.RawMessage) bool {
	switch typ {
	case "Polygon":
		var poly [][][2]float64
		if json.Unmarshal(raw, &poly) == nil && len(poly) > 0 {
			return inRing(lon, lat, poly[0])
		}
	case "MultiPolygon":
		var multi [][][][2]float64
		if json.Unmarshal(raw, &multi) == nil {
			for _, poly := range multi {
				if len(poly) > 0 && inRing(lon, lat, poly[0]) {
					return true
				}
			}
		}
	}
	return false
}

func inRing(lon, lat float64, ring [][2]float64) bool {
	inside := false
	for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
		xi, yi, xj, yj := ring[i][0], ring[i][1], ring[j][0], ring[j][1]
		if (yi > lat) != (yj > lat) && lon < (xj-xi)*(lat-yi)/(yj-yi)+xi {
			inside = !inside
		}
	}
	return inside
}

func newGet(ctx context.Context, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err == nil {
		req.Header.Set("User-Agent", "VantageCamLive/3.0")
	}
	return req, err
}

func readAllLimit(r io.Reader, n int64) ([]byte, error) { return io.ReadAll(io.LimitReader(r, n)) }
