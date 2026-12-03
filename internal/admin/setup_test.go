package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/settings"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winfw"
)

// local sends a request as if from this PC (or not).
func local(t *testing.T, h http.Handler, method, path, body string, fromPC bool, mod func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if fromPC {
		req.RemoteAddr, req.Host = "127.0.0.1:50000", "127.0.0.1:9999"
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if mod != nil {
		mod(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFirstRunWizardOnlyFromThisPC(t *testing.T) {
	s, _, h := newServer(t, "")
	s.Wizard.Enabled = true
	// Another machine: no wizard, no login creation.
	if rec := local(t, h, "GET", "/setup", "", false, nil); rec.Code != 503 {
		t.Fatalf("remote setup page: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"0123456789ab"}`, false, nil); rec.Code != 503 {
		t.Fatalf("remote password: %d", rec.Code)
	}
	// A page that rebinds a domain to 127.0.0.1 sends its own Host name.
	rebind := func(r *http.Request) { r.Host = "evil.example:9999" }
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"0123456789ab"}`, true, rebind); rec.Code != 503 {
		t.Fatalf("rebinding: %d", rec.Code)
	}
	// This PC: "/" goes to the wizard, which only allows creating the login.
	if rec := local(t, h, "GET", "/", "", true, nil); rec.Code != 302 || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("redirect: %d %v", rec.Code, rec.Header())
	}
	if rec := local(t, h, "GET", "/setup", "", true, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "VantageCam Live setup") {
		t.Fatalf("page: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/apply", `{}`, true, nil); rec.Code != 401 {
		t.Fatalf("apply before login: %d", rec.Code)
	}
	// A cross-site form cannot send JSON, and Origin must match.
	form := func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"0123456789ab"}`, true, form); rec.Code != 415 {
		t.Fatalf("text/plain: %d", rec.Code)
	}
	cross := func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"0123456789ab"}`, true, cross); rec.Code != 403 {
		t.Fatalf("cross origin: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"short"}`, true, nil); rec.Code != 400 {
		t.Fatalf("short password: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/password", `{"user":"bob","password":"lake-simcoe-2026"}`, true, nil); rec.Code != 200 {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body.String())
	}
	if settings.Read(s.Dir)["ADMIN_USER"] != "bob" {
		t.Fatal("user name not saved")
	}
	// Now the login is required, from this PC too.
	if rec := local(t, h, "POST", "/api/setup/password", `{"password":"another-password"}`, true, nil); rec.Code != 401 {
		t.Fatalf("second password without login: %d", rec.Code)
	}
	authed := func(r *http.Request) { r.SetBasicAuth("bob", "lake-simcoe-2026") }
	rec := local(t, h, "GET", "/api/setup/state", "", false, authed)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"first_run":false`) {
		t.Fatalf("state: %d %s", rec.Code, rec.Body.String())
	}
	if rec := local(t, h, "GET", "/api/status", "", false, authed); rec.Code != 200 {
		t.Fatalf("new user name not accepted: %d", rec.Code)
	}
}

func TestWizardDisabledIs404(t *testing.T) {
	_, _, h := newServer(t, pass)
	rec, _ := do(t, h, "GET", "/setup", "", true, "")
	if rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestSetupApply(t *testing.T) {
	s, _, h := newServer(t, pass)
	s.Wizard.Enabled = true
	var gotMode string
	var gotPorts winfw.Ports
	s.Wizard.Firewall = func(_ context.Context, mode string, p winfw.Ports) error {
		gotMode, gotPorts = mode, p
		return nil
	}
	authed := func(r *http.Request) { r.SetBasicAuth("cam_admin", pass) }
	bad := `{"settings":{"VIDEO_FPS":"7"}}`
	if rec := local(t, h, "POST", "/api/setup/apply", bad, false, authed); rec.Code != 400 {
		t.Fatalf("bad fps: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/apply", `{"settings":{"FFMPEG_BIN":"evil.exe"}}`, false, authed); rec.Code != 400 {
		t.Fatalf("unlisted setting: %d", rec.Code)
	}
	if rec := local(t, h, "POST", "/api/setup/apply", `{"secrets":{"rtsp_source":"http://nope"}}`, false, authed); rec.Code != 400 {
		t.Fatalf("bad camera: %d", rec.Code)
	}
	body := `{"settings":{"YOUTUBE_WIDTH":"1920","YOUTUBE_HEIGHT":"1080","VIDEO_FPS":"30","YOUTUBE_BITRATE":"6000k",
	 "ENCODER_PRIORITY":"qsv,x264","WEATHER_LOCATION":"Barrie, Ontario","WEATHER_LAT":"44.3894","WEATHER_LON":"-79.6903",
	 "WEATHER_TIMEZONE":"America/Toronto"},
	 "secrets":{"rtsp_source":"rtsp://admin:pw@192.168.1.64:554/Streaming/Channels/101","youtube_key":"abcd-efgh-ijkl"},
	 "network":{"mode":"lan","open_audio":true},"complete":true}`
	rec := local(t, h, "POST", "/api/setup/apply", body, false, authed)
	if rec.Code != 200 {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body.String())
	}
	saved := settings.Read(s.Dir)
	if saved["YOUTUBE_WIDTH"] != "1920" || saved["ADMIN_BIND"] != "0.0.0.0" || saved["AUDIO_API_BIND"] != "0.0.0.0:9998" ||
		saved["FIREWALL_MODE"] != "lan" || saved["WEATHER_LOCATION"] != "Barrie, Ontario" {
		t.Fatalf("settings %v", saved)
	}
	if s.secret("youtube_key") != "abcd-efgh-ijkl" || !strings.HasPrefix(s.secret("rtsp_source"), "rtsp://admin:pw@") {
		t.Fatal("secrets not saved")
	}
	if gotMode != "lan" || gotPorts.Admin != 9999 || !gotPorts.AudioOpen || gotPorts.RTSPOpen {
		t.Fatalf("firewall %q %+v", gotMode, gotPorts)
	}
	if !s.setupDone().Completed {
		t.Fatal("not marked complete")
	}
	// The answer never carries the secrets back.
	if strings.Contains(rec.Body.String(), "abcd-efgh") || strings.Contains(rec.Body.String(), ":pw@") {
		t.Fatalf("leaked: %s", rec.Body.String())
	}
	// Back to this PC only.
	local(t, h, "POST", "/api/setup/apply", `{"network":{"mode":"local","open_audio":true}}`, false, authed)
	saved = settings.Read(s.Dir)
	if saved["ADMIN_BIND"] != "127.0.0.1" || saved["AUDIO_API_BIND"] != "127.0.0.1:9998" || saved["FIREWALL_OPEN_AUDIO"] != "false" {
		t.Fatalf("local %v", saved)
	}
	_ = os.Remove(s.p("setup_state.json"))
}

func TestLoginLockout(t *testing.T) {
	s, _, h := newServer(t, pass)
	now := time.Unix(1_800_000_000, 0)
	s.Now = func() time.Time { return now }
	wrong := func(r *http.Request) { r.SetBasicAuth("cam_admin", "nope") }
	for i := 0; i < lockoutFailures; i++ {
		if rec := local(t, h, "GET", "/api/status", "", false, wrong); rec.Code != 401 {
			t.Fatalf("try %d: %d", i, rec.Code)
		}
	}
	right := func(r *http.Request) { r.SetBasicAuth("cam_admin", pass) }
	if rec := local(t, h, "GET", "/api/status", "", false, right); rec.Code != 429 {
		t.Fatalf("locked out: %d", rec.Code)
	}
	// Another address is not affected.
	other := func(r *http.Request) { r.RemoteAddr = "198.51.100.9:1"; r.SetBasicAuth("cam_admin", pass) }
	if rec := local(t, h, "GET", "/api/status", "", false, other); rec.Code != 200 {
		t.Fatalf("other ip: %d", rec.Code)
	}
	now = now.Add(lockoutWindow + time.Second)
	if rec := local(t, h, "GET", "/api/status", "", false, right); rec.Code != 200 {
		t.Fatalf("after the wait: %d", rec.Code)
	}
}
