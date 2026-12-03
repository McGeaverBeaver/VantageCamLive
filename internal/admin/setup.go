package admin

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/settings"
	"github.com/McGeaverBeaver/VantageCamLive/internal/setup"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winfw"
)

//go:embed setup.html
var setupPage []byte

// WizardHooks connect the setup wizard to the parts of the program it
// changes. The wizard is served only when Enabled.
type WizardHooks struct {
	Enabled   bool   // Windows install, or SETUP_WIZARD=true
	FFprobe   string // for the camera test
	IsService bool   // running as the Windows service
	// Restart restarts the whole program so new settings apply (nil: the
	// operator restarts it).
	Restart func() error
	// Firewall replaces the Windows Firewall rules (nil off Windows).
	Firewall func(ctx context.Context, mode string, p winfw.Ports) error
	// Networks lists "Name: Category" for each connected network (Windows).
	Networks func(ctx context.Context) []string
}

// WizardDefault says whether this build serves the wizard by default.
func WizardDefault() bool {
	if v := strings.ToLower(os.Getenv("SETUP_WIZARD")); v != "" {
		return v == "true"
	}
	return runtime.GOOS == "windows"
}

// ---------------------------------------------------------------- login lockout

// loginLimiter blocks an address for 10 minutes after 10 wrong logins
// within 10 minutes.
type loginLimiter struct {
	mu    sync.Mutex
	hits  map[string][]time.Time
	until map[string]time.Time
}

const (
	lockoutFailures = 10
	lockoutWindow   = 10 * time.Minute
)

func (l *loginLimiter) blocked(ip string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.until[ip]; ok {
		if now.Before(t) {
			return t.Sub(now)
		}
		delete(l.until, ip)
	}
	return 0
}

func (l *loginLimiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits, l.until = map[string][]time.Time{}, map[string]time.Time{}
	}
	var keep []time.Time
	for _, t := range l.hits[ip] {
		if now.Sub(t) < lockoutWindow {
			keep = append(keep, t)
		}
	}
	keep = append(keep, now)
	if len(keep) >= lockoutFailures {
		l.until[ip] = now.Add(lockoutWindow)
		keep = nil
	}
	l.hits[ip] = keep
	if len(l.hits) > 10000 { // never grow without bound
		l.hits = map[string][]time.Time{}
	}
}

func (l *loginLimiter) ok(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, ip)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) adminUser() string {
	s.userMu.RLock()
	defer s.userMu.RUnlock()
	if s.userName != "" {
		return s.userName
	}
	return s.Cfg.User
}

// localRequest is true when the request comes from this PC and names this
// PC as the host (a web page elsewhere cannot rebind its name to us).
func localRequest(r *http.Request) bool {
	ip := net.ParseIP(remoteIP(r))
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// sameOrigin rejects cross-site POSTs: a browser always sends Origin on them.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		return o == ""
	}
	return o == "http://"+r.Host || o == "https://"+r.Host
}

const firstRunRemotePage = "<html><body style='font-family:sans-serif;background:#111;color:#eee;" +
	"display:flex;align-items:center;justify-content:center;height:100vh'>" +
	"<div style='max-width:540px'><h2>&#128274; VantageCam Live is not set up yet</h2>" +
	"<p>Finish the setup wizard on the PC that runs VantageCam Live (tray icon, " +
	"<b>Setup wizard</b>). For safety the first login can only be created there.</p></div></body></html>"

func isSetupPath(path string) bool {
	return path == "/setup" || strings.HasPrefix(path, "/api/setup/")
}

// handleSetup serves the wizard. Before an admin password exists, only this
// PC may open it, and only to create the login; after that it needs the login
// like every other page.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !s.Wizard.Enabled {
		sendJSON(w, obj{"error": "Not found"}, 404)
		return
	}
	path := r.URL.Path
	if !s.PasswordUsable() {
		if !localRequest(r) && !s.setupCodeOK(r) {
			// A headless install has a setup code (setupcode.go).
			if s.trySetupCode(w, r) {
				return
			}
			sendBytes(w, []byte(firstRunRemotePage), "text/html; charset=utf-8", 503, "")
			return
		}
		allowed := (r.Method == http.MethodGet && (path == "/setup" || path == "/api/setup/state")) ||
			(r.Method == http.MethodPost && path == "/api/setup/password")
		if !allowed {
			sendJSON(w, obj{"error": "create the admin login first"}, 401)
			return
		}
	} else if !s.checkAuth(w, r) {
		return
	}
	if r.Method == http.MethodPost {
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if strings.ToLower(ct) != "application/json" {
			sendJSON(w, obj{"ok": false, "message": "send application/json"}, 415)
			return
		}
		if !sameOrigin(r) {
			sendJSON(w, obj{"ok": false, "message": "cross-site request refused"}, 403)
			return
		}
	}
	ctx := r.Context()
	switch {
	case r.Method == http.MethodGet && path == "/setup":
		sendBytes(w, setupPage, "text/html; charset=utf-8", 200, "")
	case r.Method == http.MethodGet && path == "/api/setup/state":
		sendJSON(w, s.setupState(ctx), 200)
	case r.Method == http.MethodGet && path == "/api/setup/geocode":
		places, err := setup.Geocode(ctx, r.URL.Query().Get("q"))
		if err != nil {
			sendJSON(w, obj{"ok": false, "message": "place search failed: " + err.Error()}, 502)
			return
		}
		sendJSON(w, obj{"ok": true, "places": orEmptyList(places)}, 200)
	case r.Method == http.MethodPost && path == "/api/setup/password":
		s.setupPassword(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/onvif/scan":
		cams, err := setup.Discover(ctx, 3*time.Second)
		if err != nil {
			sendJSON(w, obj{"ok": false, "message": err.Error()}, 200)
			return
		}
		sendJSON(w, obj{"ok": true, "cameras": orEmptyList(cams)}, 200)
	case r.Method == http.MethodPost && path == "/api/setup/onvif/streams":
		s.setupONVIF(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/camera/test":
		s.setupCameraTest(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/encoders":
		s.setupEncoders(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/upnp":
		s.setupUPnP(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/apply":
		s.setupApply(w, r)
	case r.Method == http.MethodPost && path == "/api/setup/restart":
		if s.Wizard.Restart == nil {
			sendJSON(w, obj{"ok": false, "message": "restart VantageCam Live yourself to apply the new settings"}, 200)
			return
		}
		s.log("Setup wizard: restarting to apply the new settings")
		s.record("setup", "Restarting to apply the setup wizard's settings", "info")
		go func() {
			time.Sleep(500 * time.Millisecond) // let this answer go out first
			if err := s.Wizard.Restart(); err != nil {
				s.log("Setup wizard: restart failed: " + err.Error())
			}
		}()
		sendJSON(w, obj{"ok": true, "message": "restarting"}, 200)
	default:
		sendJSON(w, obj{"error": "Not found"}, 404)
	}
}

func orEmptyList[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// ---------------------------------------------------------------- state

// wizardSettings are the settings.env names the wizard may write, with a
// check for each value ("" always means "use the default").
var wizardSettings = map[string]*regexp.Regexp{
	"YOUTUBE_WIDTH":       regexp.MustCompile(`^(640|854|1280|1920|2560|3840)$`),
	"YOUTUBE_HEIGHT":      regexp.MustCompile(`^(360|480|720|1080|1440|2160)$`),
	"VIDEO_FPS":           regexp.MustCompile(`^(24|25|30|50|60)$`),
	"YOUTUBE_BITRATE":     regexp.MustCompile(`^[0-9]{3,6}k$`),
	"ENCODER_PRIORITY":    regexp.MustCompile(`^(auto|(nvenc|qsv|amf|vaapi|x264)(,(nvenc|qsv|amf|vaapi|x264))*)$`),
	"HARDWARE_ACCEL":      regexp.MustCompile(`^(true|false)$`),
	"FALLBACK_ENABLED":    regexp.MustCompile(`^(true|false)$`),
	"WATCHDOG_ENABLED":    regexp.MustCompile(`^(true|false)$`),
	"WEATHER_ENABLED":     regexp.MustCompile(`^(true|false)$`),
	"ENABLE_LOCAL_STREAM": regexp.MustCompile(`^(true|false)$`),
	"SCALING_MODE":        regexp.MustCompile(`^(fill|fit)$`),
	"DAY_NIGHT_MODE":      regexp.MustCompile(`^(sun|clock)$`),
	"WEATHER_LOCATION":    regexp.MustCompile(`^[\p{L}\p{N} .,'()-]{1,80}$`),
	"WEATHER_LAT":         regexp.MustCompile(`^-?[0-9]{1,2}(\.[0-9]{1,6})?$`),
	"WEATHER_LON":         regexp.MustCompile(`^-?[0-9]{1,3}(\.[0-9]{1,6})?$`),
	"WEATHER_TIMEZONE":    regexp.MustCompile(`^[A-Za-z_]+(/[A-Za-z0-9_+-]+){0,2}$`),
	"ALERT_COUNTRY":       regexp.MustCompile(`^(CA|US|ca|us|auto|none)$`),
	"UPNP_PORT_MAP":       regexp.MustCompile(`^(true|false)$`),
}

// wizardSecrets may be set from the wizard ("" leaves a secret unchanged).
var wizardSecrets = []string{"rtsp_source", "youtube_key", "youtube_vertical_key", "simulcast_urls",
	"gemini_api_key", "discord_webhook_url", "ha_token", "audio_api_key"}

type setupStateFile struct {
	Completed   bool  `json:"completed"`
	CompletedAt int64 `json:"completed_at,omitempty"`
}

func (s *Server) setupDone() setupStateFile {
	var st setupStateFile
	if data, err := os.ReadFile(s.p("setup_state.json")); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func (s *Server) setupState(ctx context.Context) obj {
	first := !s.PasswordUsable()
	out := obj{
		"first_run":    first,
		"user":         s.adminUser(),
		"os":           runtime.GOOS,
		"is_service":   s.Wizard.IsService,
		"completed":    s.setupDone().Completed,
		"min_password": minPassword,
	}
	if first {
		return out
	}
	have := obj{}
	for _, n := range wizardSecrets {
		have[n] = s.secret(n) != ""
	}
	saved := settings.Read(s.Dir)
	effective := obj{}
	for k := range wizardSettings {
		effective[k] = os.Getenv(k)
	}
	for _, k := range []string{"ADMIN_BIND", "ADMIN_PORT", "AUDIO_API_BIND", "FIREWALL_MODE", "FIREWALL_OPEN_AUDIO", "FIREWALL_OPEN_RTSP"} {
		effective[k] = os.Getenv(k)
	}
	var networks []string
	if s.Wizard.Networks != nil {
		nctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		networks = s.Wizard.Networks(nctx)
		cancel()
	}
	cfg := engine.ConfigFromEnv()
	merge(out, obj{
		"secrets":        have,
		"camera":         secrets.Masked("rtsp_source", s.secret("rtsp_source")),
		"saved":          saved,
		"effective":      effective,
		"admin_port":     s.Cfg.Port,
		"admin_bind":     s.Cfg.Bind,
		"interfaces":     orEmptyList(setup.Interfaces()),
		"networks":       orEmptyList(networks),
		"public_network": winfw.HasPublic(networks),
		"templates":      setup.Templates,
		"can_restart":    s.Wizard.Restart != nil,
		"can_firewall":   s.Wizard.Firewall != nil,
		"width":          cfg.YouTubeWidth,
		"height":         cfg.YouTubeHeight,
		"fps":            cfg.VideoFPS,
		"encoder":        cfg.EncoderPriority,
	})
	return out
}

// ---------------------------------------------------------------- login

const minPassword = 10

func (s *Server) setupPassword(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 8*1024)
	if !ok {
		return
	}
	user := strings.TrimSpace(str(req["user"]))
	pass := str(req["password"])
	if user == "" {
		user = s.adminUser()
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,40}$`).MatchString(user) {
		sendJSON(w, obj{"ok": false, "message": "the user name may use letters, digits and _ . @ - only"}, 400)
		return
	}
	if len([]rune(pass)) < minPassword {
		sendJSON(w, obj{"ok": false, "message": fmt.Sprintf("use at least %d characters", minPassword)}, 400)
		return
	}
	if KnownDefaultPasswords[pass] || strings.EqualFold(pass, user) {
		sendJSON(w, obj{"ok": false, "message": "pick a password that is not a default or the user name"}, 400)
		return
	}
	if msg := secrets.Validate("admin_pass", pass); msg != "" {
		sendJSON(w, obj{"ok": false, "message": "the password " + msg}, 400)
		return
	}
	if user != s.Cfg.User || os.Getenv("ADMIN_USER") != "" || settings.Read(s.Dir)["ADMIN_USER"] != "" {
		if err := settings.Update(s.Dir, map[string]string{"ADMIN_USER": user}); err != nil {
			sendJSON(w, obj{"ok": false, "message": "could not save the user name: " + err.Error()}, 500)
			return
		}
	}
	ok2, msg, status := s.replaceSecret("admin_pass", pass)
	if !ok2 {
		sendJSON(w, obj{"ok": false, "message": msg}, status)
		return
	}
	s.userMu.Lock()
	s.userName = user
	s.userMu.Unlock()
	s.clearSetupCode() // the login protects the wizard from now on
	s.log("Setup wizard: admin login saved for " + user)
	sendJSON(w, obj{"ok": true, "user": user, "message": "Login saved"}, 200)
}

// ---------------------------------------------------------------- camera

func (s *Server) setupONVIF(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 8*1024)
	if !ok {
		return
	}
	xaddr := strings.TrimSpace(str(req["xaddr"]))
	if xaddr == "" {
		if ip := strings.TrimSpace(str(req["ip"])); ip != "" {
			xaddr = "http://" + ip + "/onvif/device_service"
		}
	}
	if !strings.HasPrefix(xaddr, "http://") && !strings.HasPrefix(xaddr, "https://") {
		sendJSON(w, obj{"ok": false, "message": "pick a camera or type its address"}, 400)
		return
	}
	o := &setup.ONVIF{XAddr: xaddr, User: str(req["user"]), Password: str(req["password"])}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, profiles, err := o.Streams(ctx)
	if err != nil {
		sendJSON(w, obj{"ok": false, "message": err.Error(), "device": info}, 200)
		return
	}
	// The stream addresses carry the password; they go back to this page
	// only (the redactor would mask them, so send them as they are).
	list := make([]map[string]any, 0, len(profiles))
	for _, p := range profiles {
		list = append(list, map[string]any{"token": p.Token, "name": p.Name, "encoding": p.Encoding,
			"width": p.Width, "height": p.Height, "fps": p.FPS, "rtsp": p.RTSP})
	}
	sendRaw(w, obj{"ok": true, "device": info, "profiles": list}, 200)
}

func (s *Server) setupCameraTest(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 8*1024)
	if !ok {
		return
	}
	u := strings.TrimSpace(str(req["url"]))
	if u == "" {
		u = s.secret("rtsp_source")
	}
	if u == "" {
		sendJSON(w, obj{"ok": false, "error": "enter the camera address first"}, 400)
		return
	}
	ffprobe := s.Wizard.FFprobe
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	res := setup.TestCamera(r.Context(), ffprobe, s.Cfg.FFmpeg, u)
	sendJSON(w, res, 200)
}

// ---------------------------------------------------------------- encoders

var encoderTestMu sync.Mutex

func (s *Server) setupEncoders(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 8*1024)
	if !ok {
		return
	}
	if !encoderTestMu.TryLock() {
		sendJSON(w, obj{"ok": false, "message": "an encoder test is already running"}, 409)
		return
	}
	defer encoderTestMu.Unlock()
	cfg := engine.ConfigFromEnv()
	width, height, fps := intOr(req["width"], cfg.YouTubeWidth), intOr(req["height"], cfg.YouTubeHeight), intOr(req["fps"], cfg.VideoFPS)
	width, height, fps = max(320, min(3840, width)), max(240, min(2160, height)), max(15, min(60, fps))
	base := pipeline.Settings{VAAPIDevice: cfg.VAAPIDevice, SoftwarePreset: cfg.SoftwarePreset, SoftwareCRF: cfg.SoftwareCRF}
	ctx := r.Context()
	gpus := setup.GPUs(ctx)
	results := setup.TestEncoders(ctx, cfg.FFmpeg, base, width, height, fps)
	sendJSON(w, obj{"ok": true, "gpus": orEmptyList(gpus), "results": results,
		"recommended": setup.Recommend(results), "width": width, "height": height, "fps": fps}, 200)
}

func intOr(v any, def int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(x); err == nil {
			return n
		}
	}
	return def
}

// ---------------------------------------------------------------- router

func (s *Server) setupUPnP(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 8*1024)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	router, err := setup.FindRouter(ctx)
	if err != nil {
		sendJSON(w, obj{"ok": false, "found": false, "message": err.Error()}, 200)
		return
	}
	ext, extErr := router.ExternalIP(ctx)
	out := obj{"ok": true, "found": true, "router": router.Name, "local_ip": router.LocalIP,
		"external_ip": ext, "behind_second_nat": ext != "" && setup.IsPrivateIPv4(ext), "port": s.Cfg.Port}
	if extErr != nil {
		out["external_error"] = extErr.Error()
	}
	switch str(req["action"]) {
	case "map":
		if err := router.AddPortMapping(ctx, s.Cfg.Port); err != nil {
			out["ok"], out["message"] = false, err.Error()
		} else {
			out["mapped"] = true
			out["message"] = fmt.Sprintf("The router now forwards port %d to this PC", s.Cfg.Port)
			s.record("setup", fmt.Sprintf("Router port %d forwarded to this PC (UPnP)", s.Cfg.Port), "info")
		}
	case "unmap":
		if err := router.DeletePortMapping(ctx, s.Cfg.Port); err != nil {
			out["ok"], out["message"] = false, err.Error()
		} else {
			out["mapped"] = false
			out["message"] = "Port forward removed"
		}
	}
	sendJSON(w, out, 200)
}

// ---------------------------------------------------------------- apply

func (s *Server) setupApply(w http.ResponseWriter, r *http.Request) {
	req, ok := jsonBody(w, r, 64*1024)
	if !ok {
		return
	}
	changes := map[string]string{}
	if m, ok := req["settings"].(map[string]any); ok {
		for k, v := range m {
			re, known := wizardSettings[k]
			val, isStr := v.(string)
			if !known || !isStr {
				sendJSON(w, obj{"ok": false, "message": "unknown setting " + k}, 400)
				return
			}
			val = strings.TrimSpace(val)
			if val != "" && !re.MatchString(val) {
				sendJSON(w, obj{"ok": false, "message": fmt.Sprintf("%s: %q is not a valid value", k, val)}, 400)
				return
			}
			changes[k] = val
		}
	}
	newSecrets := map[string]string{}
	if m, ok := req["secrets"].(map[string]any); ok {
		for k, v := range m {
			val, isStr := v.(string)
			allowed := false
			for _, n := range wizardSecrets {
				allowed = allowed || n == k
			}
			if !allowed || !isStr {
				sendJSON(w, obj{"ok": false, "message": "unknown secret " + k}, 400)
				return
			}
			if val = strings.TrimSpace(val); val == "" {
				continue
			}
			if msg := secrets.Validate(k, val); msg != "" {
				sendJSON(w, obj{"ok": false, "message": fmt.Sprintf("%s: the value %s", k, msg)}, 400)
				return
			}
			newSecrets[k] = val
		}
	}
	mode := ""
	var ports winfw.Ports
	if n, ok := req["network"].(map[string]any); ok {
		mode = str(n["mode"])
		valid := false
		for _, m := range winfw.Modes {
			valid = valid || m == mode
		}
		if !valid {
			sendJSON(w, obj{"ok": false, "message": "network mode must be local, lan or internet"}, 400)
			return
		}
		openAudio, _ := n["open_audio"].(bool)
		openRTSP, _ := n["open_rtsp"].(bool)
		bind := "127.0.0.1"
		if mode != "local" {
			bind = "0.0.0.0"
			if ip := strings.TrimSpace(str(n["bind_ip"])); ip != "" {
				if net.ParseIP(ip) == nil {
					sendJSON(w, obj{"ok": false, "message": "bind address is not an IP address"}, 400)
					return
				}
				bind = ip
			}
		}
		audioBind := "127.0.0.1:9998"
		if openAudio && mode != "local" {
			audioBind = "0.0.0.0:9998"
		}
		changes["ADMIN_BIND"] = bind
		changes["AUDIO_API_BIND"] = audioBind
		changes["FIREWALL_MODE"] = mode
		changes["FIREWALL_OPEN_AUDIO"] = strconv.FormatBool(openAudio && mode != "local")
		changes["FIREWALL_OPEN_RTSP"] = strconv.FormatBool(openRTSP && mode != "local")
		if mode != "internet" {
			changes["UPNP_PORT_MAP"] = ""
		}
		ports = winfw.Ports{Admin: s.Cfg.Port, Audio: 9998, RTSP: 8554,
			AudioOpen: openAudio && mode != "local", RTSPOpen: openRTSP && mode != "local"}
	}

	var messages []string
	for _, name := range wizardSecrets {
		val, ok := newSecrets[name]
		if !ok {
			continue
		}
		if ok2, msg, _ := s.replaceSecret(name, val); !ok2 {
			sendJSON(w, obj{"ok": false, "message": name + ": " + msg}, 400)
			return
		}
		messages = append(messages, "Saved "+secretLabel(name))
	}
	if len(changes) > 0 {
		if err := settings.Update(s.Dir, changes); err != nil {
			sendJSON(w, obj{"ok": false, "message": "could not save settings.env: " + err.Error()}, 500)
			return
		}
		messages = append(messages, fmt.Sprintf("Saved %d setting(s)", len(changes)))
	}
	if mode != "" {
		if s.Wizard.Firewall != nil {
			fctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			err := s.Wizard.Firewall(fctx, mode, ports)
			cancel()
			if err != nil {
				messages = append(messages, "Firewall rules NOT changed: "+err.Error())
			} else if mode == "local" {
				messages = append(messages, "Firewall: no inbound rules (this PC only)")
			} else {
				messages = append(messages, "Firewall rules updated for "+map[string]string{"lan": "the home network", "internet": "the internet"}[mode])
			}
		}
	}
	if b, _ := req["complete"].(bool); b {
		st := setupStateFile{Completed: true, CompletedAt: s.now().Unix()}
		data, _ := json.MarshalIndent(st, "", "  ")
		_ = render.WriteFileAtomic(s.p("setup_state.json"), data)
		s.record("setup", "Setup wizard finished", "info")
	}
	s.log("Setup wizard: " + strings.Join(messages, "; "))
	sendJSON(w, obj{"ok": true, "messages": orEmptyList(messages), "restart_needed": len(changes) > 0 || len(newSecrets) > 0,
		"can_restart": s.Wizard.Restart != nil}, 200)
}

func secretLabel(name string) string {
	for _, sp := range secrets.Specs {
		if sp.Name == name {
			return sp.Label
		}
	}
	return name
}
