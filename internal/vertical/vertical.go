// Package vertical holds the dedicated 9:16 YouTube stream's settings and
// status, a port of vertical_stream.py.
//
// The broadcast encoder splits its composited 2560x1440 picture in two: the
// 16:9 output is untouched, the second branch takes the centre 9:16 (what the
// layout editor's mobile crop guide shows), scales it and encodes it. Files in
// the config folder are the same as the Python version's:
// vertical_stream.json (settings) and vertical_status.json (forwarder state).
package vertical

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
)

// Canvas and the centre 9:16 crop of it.
const (
	CanvasW = 2560
	CanvasH = 1440
	CropW   = CanvasH * 9 / 16 // 810
	CropH   = CanvasH
	CropX   = (CanvasW - CropW) / 2 // 875
	CropY   = 0

	DefaultURL = "rtmp://a.rtmp.youtube.com/live2"
	KeySecret  = "youtube_vertical_key"
)

// Resolutions offered, in the WebUI's order.
var Resolutions = []string{"1080x1920", "810x1440"}

// Size returns the output width and height of a resolution name.
func Size(res string) (int, int) {
	if res == "810x1440" {
		return 810, 1440
	}
	return 1080, 1920
}

// States are the forwarder states shown in the WebUI.
var States = map[string]string{
	"off":         "Off",
	"no_key":      "No stream key",
	"waiting":     "Waiting for the encoder",
	"connecting":  "Connecting",
	"streaming":   "Streaming",
	"retrying":    "Retrying",
	"suspended":   "Suspended",
	"unsupported": "Not available in this mode",
}

// Settings is vertical_stream.json.
type Settings struct {
	Enabled     bool   `json:"enabled"`
	URL         string `json:"url"`
	Resolution  string `json:"resolution"`
	BitrateKbps int    `json:"bitrate_kbps"`
	// FollowPrivacy keeps the vertical broadcast's visibility the same as the
	// primary's (youtube.Service's privacy sync).
	FollowPrivacy bool `json:"follow_privacy"`
}

// Defaults are the settings on a fresh install.
func Defaults() Settings {
	return Settings{URL: DefaultURL, Resolution: "1080x1920", BitrateKbps: 6000, FollowPrivacy: true}
}

func validURL(v any) string {
	u, _ := v.(string)
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	low := strings.ToLower(u)
	if !(strings.HasPrefix(low, "rtmp://") || strings.HasPrefix(low, "rtmps://")) || len([]rune(u)) > 300 {
		return ""
	}
	if strings.IndexFunc(u, unicode.IsSpace) >= 0 {
		return ""
	}
	return u
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case int:
		return x != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return true
}

func pyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	}
	return fmt.Sprint(v)
}

// Sanitize turns any decoded JSON into valid settings.
func Sanitize(raw map[string]any) Settings {
	d := Defaults()
	s := d
	if v, ok := raw["enabled"]; ok {
		s.Enabled = truthy(v)
	}
	if v, ok := raw["url"]; ok {
		if u := validURL(v); u != "" {
			s.URL = u
		}
	}
	if v, ok := raw["resolution"]; ok {
		r := pyStr(v)
		for _, ok := range Resolutions {
			if ok == r {
				s.Resolution = r
			}
		}
	}
	if v, ok := raw["bitrate_kbps"]; ok {
		br := d.BitrateKbps
		var f float64
		var err error
		switch x := v.(type) {
		case float64:
			f = x
		case int:
			f = float64(x)
		case json.Number:
			f, err = x.Float64()
		case string:
			f, err = strconv.ParseFloat(strings.TrimSpace(x), 64)
		case bool:
			f = map[bool]float64{true: 1, false: 0}[x]
		default:
			err = fmt.Errorf("bad")
		}
		if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			br = int(f)
		}
		s.BitrateKbps = max(1000, min(20000, br))
	}
	if v, ok := raw["follow_privacy"]; ok {
		s.FollowPrivacy = truthy(v)
	}
	return s
}

// AsMap is the settings as a JSON-like map, for merging a partial save.
func (s Settings) AsMap() map[string]any {
	return map[string]any{"enabled": s.Enabled, "url": s.URL, "resolution": s.Resolution,
		"bitrate_kbps": s.BitrateKbps, "follow_privacy": s.FollowPrivacy}
}

// Store reads and writes the vertical stream's files.
type Store struct {
	Dir        string
	RuntimeDir string
	Secrets    *secrets.Store
	Now        func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) SettingsFile() string  { return filepath.Join(s.Dir, "vertical_stream.json") }
func (s *Store) StatusFile() string    { return filepath.Join(s.Dir, "vertical_status.json") }
func (s *Store) ReconnectFile() string { return filepath.Join(s.RuntimeDir, "vertical_reconnect") }

func readMap(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return render.WriteFileAtomic(path, raw)
}

// Load returns the saved settings (defaults when missing or broken).
func (s *Store) Load() Settings { return Sanitize(readMap(s.SettingsFile())) }

// Save sanitizes and writes the settings.
func (s *Store) Save(raw map[string]any) (Settings, error) {
	st := Sanitize(raw)
	return st, writeJSON(s.SettingsFile(), st)
}

// Signature changes whenever the settings are saved (a re-save after a
// suspension is the operator's "try again").
func (s *Store) Signature(st Settings) string {
	var mtime int64
	if fi, err := os.Stat(s.SettingsFile()); err == nil {
		mtime = fi.ModTime().UnixNano()
	}
	blob, _ := json.Marshal([]any{st, mtime})
	sum := sha1.Sum(blob)
	return hex.EncodeToString(sum[:])[:12]
}

// Key is the vertical stream key ("" when unset).
func (s *Store) Key() string {
	if s.Secrets == nil {
		return ""
	}
	return s.Secrets.Get(KeySecret)
}

// ActiveKey is the vertical stream key while the vertical stream is turned
// on, else "" (the YouTube service looks for the vertical broadcast with it).
func (s *Store) ActiveKey() string {
	if !s.Load().Enabled {
		return ""
	}
	return s.Key()
}

// FollowPrivacy reports whether the vertical broadcast should follow the
// primary's visibility (only while the vertical stream is on).
func (s *Store) FollowPrivacy() bool {
	st := s.Load()
	return st.Enabled && st.FollowPrivacy
}

// HasKey is true when a vertical stream key is saved.
func (s *Store) HasKey() bool { return s.Key() != "" }

// TargetURL is the real ingest URL including the key, for the relay only.
func (s *Store) TargetURL(st Settings) string {
	key := s.Key()
	if !st.Enabled || key == "" {
		return ""
	}
	return secrets.YouTubeTarget(st.URL, key)
}

// RequestReconnect asks the forwarder to reopen its ingest connection.
func (s *Store) RequestReconnect() {
	_ = os.MkdirAll(s.RuntimeDir, 0o755)
	_ = os.WriteFile(s.ReconnectFile(), []byte(strconv.FormatInt(s.now().Unix(), 10)), 0o644)
}

// CropFilter is the FFmpeg crop for the centre 9:16.
func CropFilter() string { return fmt.Sprintf("crop=%d:%d:%d:%d", CropW, CropH, CropX, CropY) }

// Status is vertical_status.json.
type Status struct {
	State         string `json:"state"`
	Since         any    `json:"since"`
	Updated       int64  `json:"updated"`
	Note          string `json:"note"`
	LastStreaming any    `json:"last_streaming,omitempty"`
}

// WriteStatus records the forwarder state.
func (s *Store) WriteStatus(state, note string) Status {
	now := s.now().Unix()
	prev := readMap(s.StatusFile())
	var since any = now
	if prev["state"] == state {
		if v, ok := prev["since"]; ok {
			since = v
		}
	}
	if _, ok := States[state]; !ok {
		state = "retrying"
	}
	if r := []rune(note); len(r) > 300 {
		note = string(r[:300])
	}
	st := Status{State: state, Since: since, Updated: now, Note: note}
	if state == "streaming" {
		st.LastStreaming = now
	} else if truthy(prev["last_streaming"]) {
		st.LastStreaming = prev["last_streaming"]
	}
	_ = writeJSON(s.StatusFile(), st)
	return st
}

// StatusView is the status as the WebUI shows it.
type StatusView struct {
	State         string `json:"state"`
	Label         string `json:"label"`
	Since         any    `json:"since"`
	Note          any    `json:"note"`
	LastStreaming any    `json:"last_streaming"`
}

// ReadStatus returns the forwarder state; a forwarder that stopped reporting
// for 90 s is not streaming.
func (s *Store) ReadStatus() StatusView {
	st := readMap(s.StatusFile())
	state := "off"
	if v, ok := st["state"].(string); ok {
		state = v
	}
	var note any = ""
	if v, ok := st["note"]; ok {
		note = v
	}
	if state == "streaming" {
		upd, _ := st["updated"].(float64)
		if float64(s.now().Unix())-upd > 90 {
			state, note = "retrying", "no report from the forwarder for 90s"
		}
	}
	label, ok := States[state]
	if !ok {
		label = state
	}
	return StatusView{State: state, Label: label, Since: st["since"], Note: note, LastStreaming: st["last_streaming"]}
}

// View is GET /api/vertical (direct_mode is added by the admin API).
func (s *Store) View() map[string]any {
	st := s.Load()
	return map[string]any{
		"settings":    st,
		"key":         secrets.Masked(KeySecret, s.Key()),
		"has_key":     s.HasKey(),
		"status":      s.ReadStatus(),
		"crop":        map[string]int{"w": CropW, "h": CropH, "x": CropX, "y": CropY},
		"resolutions": Resolutions,
	}
}
