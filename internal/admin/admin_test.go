package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/lakefacts"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/presence"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/schedule"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/vertical"
)

type fakeEngine struct {
	mu       sync.Mutex
	pid      int
	paused   bool
	restarts []string
	nudges   int
	encoder  string
}

func (f *fakeEngine) SetEncoderChoice(p string) { f.encoder = p }

func (f *fakeEngine) Encoder() (bool, time.Time, engine.Progress) {
	return f.pid != 0, time.Now().Add(-time.Minute), engine.Progress{}
}
func (f *fakeEngine) EncoderPID() int    { return f.pid }
func (f *fakeEngine) CompositorPID() int { return 0 }
func (f *fakeEngine) Paused() bool       { return f.paused }
func (f *fakeEngine) StopBroadcast() string {
	f.paused = true
	return "stopped"
}
func (f *fakeEngine) StartBroadcast() string { f.paused = false; return "started" }
func (f *fakeEngine) Nudge()                 { f.nudges++ }
func (f *fakeEngine) Restart(reason string) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts = append(f.restarts, reason)
	if f.pid == 0 {
		return false, "No running broadcast FFmpeg process found"
	}
	return true, "Restart signal sent"
}

const pass = "a-real-password"

func newServer(t *testing.T, password string) (*Server, *fakeEngine, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ADMIN_PASS", "")
	store := &secrets.Store{File: filepath.Join(dir, "secrets.json"), Getenv: func(string) string { return "" },
		DockerDir: filepath.Join(dir, "nosecrets")}
	if password != "" {
		if err := store.Set("admin_pass", password); err != nil {
			t.Fatal(err)
		}
	}
	lib := &scenes.Library{Dir: dir}
	if _, err := lib.Init(); err != nil {
		t.Fatal(err)
	}
	ls := &layout.Store{JSONPath: filepath.Join(dir, "overlay_layout.json"), ShPath: filepath.Join(dir, "overlay_layout.sh"),
		Getenv: func(string) string { return "" }}
	fs := &lakefacts.Store{Dir: dir}
	eng := &fakeEngine{}
	s := &Server{
		Cfg:       configFrom(func(string) string { return "" }, "ffmpeg-not-here"),
		Dir:       dir,
		UI:        []byte("<html>ui</html>"),
		Secrets:   store,
		Engine:    eng,
		Events:    &events.Log{File: filepath.Join(dir, "events.jsonl")},
		Scenes:    lib,
		Layout:    ls,
		Sponsors:  &sponsors.Store{Dir: dir},
		Schedule:  &schedule.Scheduler{Dir: dir, Scenes: lib},
		Presence:  &presence.Engine{Dir: dir, Scenes: lib},
		Facts:     &lakefacts.Daemon{Store: fs, Layout: ls, Gemini: &lakefacts.Gemini{Store: fs}, Game: &lakefacts.Game{Store: fs}},
		Vertical:  &vertical.Store{Dir: dir, RuntimeDir: dir, Secrets: store},
		PreviewTo: filepath.Join(dir, "preview"),
	}
	return s, eng, s.Handler(context.Background())
}

func do(t *testing.T, h http.Handler, method, path, body string, auth bool, ctype string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth {
		req.SetBasicAuth("cam_admin", pass)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("%s %s: %v %s", method, path, err, rec.Body.String())
		}
	}
	return rec, m
}

func TestLockedWithoutRealPassword(t *testing.T) {
	_, _, h := newServer(t, "")
	rec, _ := do(t, h, "GET", "/api/status", "", true, "")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "Admin WebUI is locked") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := do(t, h, "GET", "/api/health", "", false, ""); rec.Code != 200 {
		t.Fatal("health needs no auth")
	}
}

func TestAuthAndHeaders(t *testing.T) {
	_, _, h := newServer(t, pass)
	rec, _ := do(t, h, "GET", "/api/status", "", false, "")
	// No WWW-Authenticate: that is what made browsers show their popup.
	if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("%d", rec.Code)
	}
	rec, _ = do(t, h, "GET", "/", "", true, "")
	if rec.Code != 200 || rec.Body.String() != "<html>ui</html>" {
		t.Fatal(rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-src https://www.youtube-nocookie.com") || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatal(csp)
	}
	rec, st := do(t, h, "GET", "/api/status", "", true, "")
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	for _, k := range []string{"stream", "camera", "audio", "youtube", "watchdog", "day_night", "program", "preview", "system"} {
		if _, ok := st[k]; !ok {
			t.Errorf("status lacks %s", k)
		}
	}
	if st["program"].(map[string]any)["program"] != "live" {
		t.Fatal(st["program"])
	}
}

func TestTakeAndScenes(t *testing.T) {
	s, _, h := newServer(t, pass)
	rec, m := do(t, h, "POST", "/api/program", `{"target":"away"}`, true, "application/json")
	if rec.Code != 200 || m["scenes_state"].(map[string]any)["program"] != "away" {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if evs := s.Events.Read(5, 0, nil); len(evs) != 1 || evs[0].Msg != "On air: Away" || evs[0].Level != "warn" {
		t.Fatalf("%+v", evs)
	}
	if rec, _ := do(t, h, "POST", "/api/program", `{"target":"junk"}`, true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "POST", "/api/program", `not json`, true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	rec, m = do(t, h, "POST", "/api/scenes/save", `{"id":"New1","scene":{"name":"Hello"}}`, true, "")
	if rec.Code != 200 || m["scenes_state"].(map[string]any)["scenes"].(map[string]any)["new1"] == nil {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if rec, _ := do(t, h, "GET", "/api/scenes/card?id=new1", "", true, ""); rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "POST", "/api/scenes/delete", `{"id":"away"}`, true, ""); rec.Code != 400 {
		t.Fatal("the scene on air cannot be deleted")
	}
	if rec, _ := do(t, h, "POST", "/api/scenes/delete", `{"id":"zzz"}`, true, ""); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	rec, _ = do(t, h, "GET", "/api/program/still?bus=pgm", "", true, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec, m := do(t, h, "GET", "/api/program/still?bus=pvw", "", true, ""); rec.Code != 503 || m["error"] != "no camera URL is configured" {
		t.Fatalf("%d %v", rec.Code, m)
	}
}

func TestLayoutSaveKeepsFactsSwitchInStep(t *testing.T) {
	s, eng, h := newServer(t, pass)
	eng.pid = 42
	body := `{"overlays":{"tl":{"x":10,"y":20,"w":300,"h":100,"enabled":true},"facts":{"x":0,"y":0,"w":900,"h":300,"enabled":true}}}`
	rec, m := do(t, h, "POST", "/api/layout?apply=1", body, true, "")
	if rec.Code != 200 || m["applied"] != true {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if l := s.Layout.Load(); l["tl"].X != 10 || l["tl"].W != 300 || !l["facts"].Enabled {
		t.Fatalf("%+v", l)
	}
	if !s.Facts.Store.LoadSettings().Enabled {
		t.Fatal("facts switch follows the layout box")
	}
	if len(eng.restarts) != 1 || eng.restarts[0] != "overlay layout change" {
		t.Fatal(eng.restarts)
	}
	if rec, _ := do(t, h, "POST", "/api/layout", `{"overlays":5}`, true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
}

func TestSecretsAreWriteOnly(t *testing.T) {
	s, _, h := newServer(t, pass)
	if rec, _ := do(t, h, "POST", "/api/secrets", `{"name":"gemini_api_key","value":"x"}`, true, "text/plain"); rec.Code != 415 {
		t.Fatal(rec.Code)
	}
	key := "AIzaSyTESTKEY1234567890abcdefghijklmn"
	rec, m := do(t, h, "POST", "/api/secrets", `{"name":"gemini_api_key","value":"`+key+`"}`, true, "application/json")
	if rec.Code != 200 || m["message"] != "Saved - in effect now." {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if strings.Contains(rec.Body.String(), key) {
		t.Fatal("a saved secret never leaves the box")
	}
	if s.secret("gemini_api_key") != key {
		t.Fatal("not stored")
	}
	if rec, _ := do(t, h, "POST", "/api/secrets", `{"name":"nope","value":"x"}`, true, "application/json"); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "POST", "/api/secrets", `{"name":"gemini_api_key","value":5}`, true, "application/json"); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
}

func pngData(t *testing.T) []byte {
	var buf bytes.Buffer
	png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 20, 10)))
	return buf.Bytes()
}

func multipartBody(t *testing.T, fields map[string]string, name string, data []byte) (string, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	fw, _ := mw.CreateFormFile("file", name)
	fw.Write(data)
	mw.Close()
	return buf.String(), mw.FormDataContentType()
}

func TestAdUploadListAndDelete(t *testing.T) {
	s, _, h := newServer(t, pass)
	body, ct := multipartBody(t, map[string]string{"slot": "topleft", "mode": "DAY"}, "logo one.png", pngData(t))
	rec, m := do(t, h, "POST", "/api/ads/upload", body, true, ct)
	if rec.Code != 200 {
		t.Fatalf("%d %v", rec.Code, m)
	}
	files := m["ads"].(map[string]any)["topleft"].(map[string]any)["DAY"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["name"] != "logo one.png" {
		t.Fatal(files)
	}
	// A path in the filename is reduced to its base name, as in Python.
	body, ct = multipartBody(t, map[string]string{"slot": "topleft", "mode": "DAY"}, "../evil.png", pngData(t))
	if rec, _ := do(t, h, "POST", "/api/ads/upload", body, true, ct); rec.Code != 200 ||
		!exists(filepath.Join(s.Sponsors.AdsDir(), "topleft", "DAY", "evil.png")) {
		t.Fatal(rec.Code)
	}
	bads := []string{"x.exe", ".hidden.png", "a\\b.png"}
	if runtime.GOOS == "windows" {
		// Go's multipart reader already cuts a Windows path to its base name
		// there, so "a\\b.png" arrives as "b.png": still inside the folder.
		bads = bads[:2]
	}
	for _, bad := range bads {
		body, ct := multipartBody(t, map[string]string{"slot": "topleft", "mode": "DAY"}, bad, pngData(t))
		if rec, _ := do(t, h, "POST", "/api/ads/upload", body, true, ct); rec.Code != 400 {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	body, ct = multipartBody(t, map[string]string{"slot": "topleft", "mode": "DAY"}, "fake.png", []byte("not an image"))
	if rec, m := do(t, h, "POST", "/api/ads/upload", body, true, ct); rec.Code != 400 || m["error"] != "file does not look like a valid image" {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "GET", "/api/ads/image?slot=topleft&mode=DAY&name=logo%20one.png", "", true, ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "GET", "/api/ads/image?slot=topleft&mode=DAY&name=../../secrets.json", "", true, ""); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "POST", "/api/ads/delete", `{"slot":"topleft","mode":"DAY","name":"logo one.png"}`, true, ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if exists(filepath.Join(s.Sponsors.AdsDir(), "topleft", "DAY", "logo one.png")) {
		t.Fatal("not deleted")
	}
}

func TestStreamControls(t *testing.T) {
	s, eng, h := newServer(t, pass)
	if rec, _ := do(t, h, "POST", "/api/stream/restart", "", true, ""); rec.Code != 409 {
		t.Fatal(rec.Code)
	}
	eng.pid = 7
	rec, m := do(t, h, "POST", "/api/audio/toggle", "", true, "")
	if rec.Code != 200 || m["audio"] != "unmuted" || readText(s.p("audio_mode"), "") != "unmuted" {
		t.Fatalf("%v", m)
	}
	os.WriteFile(s.p("stream_mode"), []byte("fallback"), 0o644)
	_, m = do(t, h, "POST", "/api/audio/music", "", true, "")
	if !strings.Contains(m["message"].(string), "BRB active") {
		t.Fatal(m)
	}
	if rec, _ := do(t, h, "POST", "/api/audio/loud", "", true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	do(t, h, "POST", "/api/stream/stop", "", true, "")
	if rec, _ := do(t, h, "POST", "/api/stream/retry-now", "", true, ""); rec.Code != 409 {
		t.Fatal("stopped: press Start instead")
	}
	do(t, h, "POST", "/api/stream/start", "", true, "")
	if rec, _ := do(t, h, "POST", "/api/stream/retry-now", "", true, ""); rec.Code != 200 || eng.nudges != 1 {
		t.Fatal(rec.Code)
	}
}

func TestScheduleRulesVerticalAndFacts(t *testing.T) {
	s, _, h := newServer(t, pass)
	rec, m := do(t, h, "POST", "/api/schedule", `{"enabled":true,"rules":[{"type":"clock","time":"07:00","action":"live","days":[0,1,2,3,4,5,6]}]}`, true, "")
	if rec.Code != 200 || m["message"] != "Schedule saved and running." {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if rec, _ := do(t, h, "POST", "/api/schedule", `{"rules":"x"}`, true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	rec, m = do(t, h, "POST", "/api/ha/rules", `{"enabled":true,"rules":[{"scene":"away","people":["person.bob"]},{}]}`, true, "")
	if rec.Code != 200 || m["dropped"].(float64) != 1 {
		t.Fatalf("%d %v", rec.Code, m)
	}
	rec, m = do(t, h, "POST", "/api/vertical", `{"enabled":true,"bitrate_kbps":"50000"}`, true, "")
	if rec.Code != 200 || m["message"] != "Saved. Add the vertical stream key to start it." {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if v := s.Vertical.Load(); !v.Enabled || v.BitrateKbps != 20000 || v.Resolution != "1080x1920" {
		t.Fatalf("%+v", v)
	}
	// The visibility switch alone (YouTube > Broadcasts) saves without
	// touching the encoder
	rec, m = do(t, h, "POST", "/api/vertical", `{"follow_privacy":false}`, true, "")
	if rec.Code != 200 || m["message"] != "Saved - the vertical broadcast's visibility is set separately." {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if v := s.Vertical.Load(); !v.Enabled || v.FollowPrivacy || v.BitrateKbps != 20000 {
		t.Fatalf("%+v", v)
	}
	if rec, _ := do(t, h, "POST", "/api/youtube/privacy", `{"privacy":"public","target":"sideways"}`, true, ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	rec, m = do(t, h, "POST", "/api/facts/settings", `{"lake_name":"Lake Simcoe","enabled":true}`, true, "")
	if rec.Code != 200 || !strings.Contains(m["message"].(string), "New lake") {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if !s.Layout.Load()["facts"].Enabled {
		t.Fatal("layout box follows the facts switch")
	}
	if rec, _ := do(t, h, "GET", "/api/facts/leaderboard.png", "", true, ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(t, h, "GET", "/api/facts/sample?w=900&h=300", "", true, ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestEverythingRedacted(t *testing.T) {
	s, _, h := newServer(t, pass)
	cam := "rtsp://admin:hunter2secret@10.0.0.9/stream"
	s.Secrets.Set("rtsp_source", cam)
	os.WriteFile(s.p("ffmpeg.log"), []byte("Opening "+cam+" failed\n"), 0o644)
	_, m := do(t, h, "GET", "/api/logs?name=ffmpeg", "", true, "")
	raw, _ := json.Marshal(m)
	if strings.Contains(string(raw), "hunter2secret") {
		t.Fatal(string(raw))
	}
	_, m = do(t, h, "GET", "/api/config", "", true, "")
	raw, _ = json.Marshal(m)
	if strings.Contains(string(raw), "hunter2secret") {
		t.Fatal(string(raw))
	}
}

func TestProgressParsing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "p.txt")
	os.WriteFile(p, []byte("frame=10\nfps=30.0\nbitrate=4300.2kbits/s\nout_time_ms=3723000000\nprogress=continue\nframe=20\nspeed=1.01x\n"), 0o644)
	got := ParseProgress(p, time.Now())
	if got["frame"] != "20" || got["out_time"] != "01:02:03" || got["speed"] != "1.01x" {
		t.Fatal(got)
	}
	if kbps("4300.2kbits/s") != 4300.2 || kbps("1.5Mbits/s") != 1500.0 || kbps("N/A") != nil || numX("1.01x") != 1.01 {
		t.Fatal("parse")
	}
}

func TestStreamKeyInspection(t *testing.T) {
	s, _, _ := newServer(t, pass)
	s.Secrets.Set("youtube_key", "abcd-efgh-ijkl-mnop-qrst")
	if m := s.inspectStreamKey(); m["ok"] != true {
		t.Fatal(m)
	}
}

func TestParseRTSP(t *testing.T) {
	for in, want := range map[string]string{
		"rtsp://u:p@ss@cam:8554/x": "cam 8554",
		"rtsp://[fe80::1]:99/x":    "fe80::1 99",
		"rtsp://cam/x":             "cam 554",
	} {
		h, p := parseRTSP(in)
		if got := h + " " + itoa(p); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestAudioAPI(t *testing.T) {
	dir := t.TempDir()
	key := ""
	eng := &fakeEngine{pid: 3}
	a := &AudioAPI{Dir: dir, Key: func() string { return key }, Engine: eng}
	call := func(method, path, hdr string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, nil)
		if hdr != "" {
			req.Header.Set("X-API-Key", hdr)
		}
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		var m map[string]any
		body, _ := io.ReadAll(rec.Body)
		json.Unmarshal(body, &m)
		return rec.Code, m
	}
	if c, m := call("GET", "/audio/status", ""); c != 200 || m["audio"] != "muted" {
		t.Fatal(c, m)
	}
	if c, m := call("POST", "/audio/toggle", ""); c != 200 || m["audio"] != "unmuted" || len(eng.restarts) != 1 {
		t.Fatal(c, m)
	}
	key = "sekrit"
	if c, _ := call("POST", "/audio/music", "wrong"); c != 401 {
		t.Fatal(c)
	}
	if c, _ := call("GET", "/health", ""); c != 200 {
		t.Fatal(c)
	}
	if c, m := call("POST", "/audio/music", "sekrit"); c != 200 || m["music"] != true {
		t.Fatal(c, m)
	}
	if c, _ := call("POST", "/audio/loud", "sekrit"); c != 404 {
		t.Fatal(c)
	}
}
