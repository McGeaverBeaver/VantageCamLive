package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Template is a brand's usual RTSP address. {ip}, {port}, {user} and
// {pass} are filled in by the wizard.
type Template struct {
	Brand string `json:"brand"`
	Main  string `json:"main"`
	Sub   string `json:"sub,omitempty"`
}

// Templates covers the common camera brands; ONVIF discovery is preferred
// whenever the camera supports it.
var Templates = []Template{
	{"Hikvision / HiLook / Annke", "rtsp://{user}:{pass}@{ip}:{port}/Streaming/Channels/101", "rtsp://{user}:{pass}@{ip}:{port}/Streaming/Channels/102"},
	{"Dahua / Amcrest / Lorex", "rtsp://{user}:{pass}@{ip}:{port}/cam/realmonitor?channel=1&subtype=0", "rtsp://{user}:{pass}@{ip}:{port}/cam/realmonitor?channel=1&subtype=1"},
	{"Reolink", "rtsp://{user}:{pass}@{ip}:{port}/h264Preview_01_main", "rtsp://{user}:{pass}@{ip}:{port}/h264Preview_01_sub"},
	{"Axis", "rtsp://{user}:{pass}@{ip}:{port}/axis-media/media.amp", ""},
	{"Uniview", "rtsp://{user}:{pass}@{ip}:{port}/unicast/c1/s0/live", "rtsp://{user}:{pass}@{ip}:{port}/unicast/c1/s1/live"},
	{"TP-Link Tapo / VIGI", "rtsp://{user}:{pass}@{ip}:{port}/stream1", "rtsp://{user}:{pass}@{ip}:{port}/stream2"},
	{"Ubiquiti UniFi Protect (RTSP enabled)", "rtsps://{ip}:7441/{token}?enableSrtp", ""},
	{"Foscam", "rtsp://{user}:{pass}@{ip}:{port}/videoMain", "rtsp://{user}:{pass}@{ip}:{port}/videoSub"},
	{"Wyze (RTSP firmware)", "rtsp://{user}:{pass}@{ip}:{port}/live", ""},
	{"Other / generic", "rtsp://{user}:{pass}@{ip}:{port}/", ""},
}

// Place is a geocoding result.
type Place struct {
	Name     string  `json:"name"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
	Timezone string  `json:"timezone"`
	Country  string  `json:"country_code"`
}

// GeocodeURL is Open-Meteo's free place search (the weather overlay already
// uses Open-Meteo).
var GeocodeURL = "https://geocoding-api.open-meteo.com/v1/search"

// Geocode finds places by name, for the weather and sunrise settings.
func Geocode(ctx context.Context, q string) ([]Place, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	// "Barrie, ON" style: search the first part, keep results whose region
	// or country matches the rest.
	name, rest, _ := strings.Cut(q, ",")
	rest = strings.ToLower(strings.TrimSpace(rest))
	u := GeocodeURL + "?count=10&language=en&format=json&name=" + url.QueryEscape(strings.TrimSpace(name))
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("place search answered HTTP %d", resp.StatusCode)
	}
	var body struct {
		Results []struct {
			Name     string  `json:"name"`
			Lat      float64 `json:"latitude"`
			Lon      float64 `json:"longitude"`
			Timezone string  `json:"timezone"`
			Country  string  `json:"country"`
			CC       string  `json:"country_code"`
			Admin1   string  `json:"admin1"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	var all, matched []Place
	for _, r := range body.Results {
		label := r.Name
		if r.Admin1 != "" {
			label += ", " + r.Admin1
		}
		if r.Country != "" {
			label += ", " + r.Country
		}
		p := Place{Name: label, Lat: r.Lat, Lon: r.Lon, Timezone: r.Timezone, Country: r.CC}
		all = append(all, p)
		if rest != "" && (strings.Contains(strings.ToLower(r.Admin1+" "+r.Country+" "+r.CC), rest) || abbrevMatch(r.Admin1, rest)) {
			matched = append(matched, p)
		}
	}
	if len(matched) > 0 {
		return matched, nil
	}
	return all, nil
}

// abbrevMatch lets "on" match "Ontario" and "ny" match "New York".
func abbrevMatch(region, abbr string) bool {
	if len(abbr) != 2 || region == "" {
		return false
	}
	words := strings.Fields(strings.ToLower(region))
	if len(words) >= 2 {
		return words[0][:1]+words[1][:1] == abbr
	}
	return strings.HasPrefix(words[0], abbr)
}
