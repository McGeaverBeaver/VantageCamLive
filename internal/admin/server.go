// Package admin is the admin WebUI and API server, a port of admin_api.py.
//
// It serves admin_ui.html unchanged and answers the same /api routes with the
// same JSON, so the page works against either version. Security is the same
// too: HTTP Basic auth against ADMIN_USER and the admin_pass secret
// (timing-safe), a locked page while the password is empty or a shipped
// default, no CORS, a strict CSP, and every JSON answer passed through the
// redactor so no credential can leave in an error message or state file.
package admin

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/homeassistant"
	"github.com/McGeaverBeaver/VantageCamLive/internal/lakefacts"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/presence"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/relays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/schedule"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
	"github.com/McGeaverBeaver/VantageCamLive/internal/vertical"
	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// MaxUpload is the largest image upload accepted.
const MaxUpload = 15 * 1024 * 1024

// KnownDefaultPasswords lock the WebUI until a real password is set.
var KnownDefaultPasswords = map[string]bool{"": true, "your_secure_password": true, "change_me_please": true}

// Broadcast is the engine as the admin page controls it.
type Broadcast interface {
	Encoder() (running bool, started time.Time, prog engine.Progress)
	EncoderPID() int
	CompositorPID() int
	Paused() bool
	StopBroadcast() string
	StartBroadcast() string
	Restart(reason string) (bool, string)
	Nudge()
	// SetEncoderChoice changes the encoder order from the next launch on.
	SetEncoderChoice(priority string)
}

// Config is the environment the page shows and obeys, read once at start
// like the Python server.
type Config struct {
	User, Bind      string
	Port            int
	ScalingMode     string
	WeatherEnabled  bool
	DayNightMode    string
	Width, Height   string
	HardwareAccel   bool
	LocalStream     bool
	WatchdogEnabled bool
	FallbackEnabled bool
	PreviewFPS      int
	PreviewWidth    int
	PreviewQuality  int
	PreviewIdle     time.Duration
	PreviewLowCPU   bool
	FFmpeg          string
	YouTubeURL      string
	// Getenv reads values shown on the Config page (os.Getenv by default).
	Getenv func(string) string
}

func envInt(get func(string) string, k string, def, lo, hi int) int {
	n, err := strconv.Atoi(strings.TrimSpace(get(k)))
	if err != nil {
		n = def
	}
	return max(lo, min(hi, n))
}

func envOr(get func(string) string, k, def string) string {
	if get == nil {
		get = os.Getenv
	}
	if v := get(k); v != "" {
		return v
	}
	return def
}

// ConfigFromEnv reads the same variables as admin_api.py.
func ConfigFromEnv(ffmpeg string) Config { return configFrom(os.Getenv, ffmpeg) }

func configFrom(get func(string) string, ffmpeg string) Config {
	is := func(k, def string) bool { return strings.ToLower(envOr(get, k, def)) == "true" }
	return Config{
		User:            envOr(get, "ADMIN_USER", "cam_admin"),
		Bind:            envOr(get, "ADMIN_BIND", DefaultBind()),
		Port:            envInt(get, "ADMIN_PORT", 9999, 1, 65535),
		ScalingMode:     envOr(get, "SCALING_MODE", "fill"),
		WeatherEnabled:  is("WEATHER_ENABLED", "true"),
		DayNightMode:    strings.ToLower(strings.TrimSpace(envOr(get, "DAY_NIGHT_MODE", "sun"))),
		Width:           envOr(get, "YOUTUBE_WIDTH", "2560"),
		Height:          envOr(get, "YOUTUBE_HEIGHT", "1440"),
		HardwareAccel:   is("HARDWARE_ACCEL", "true"),
		LocalStream:     is("ENABLE_LOCAL_STREAM", "false"),
		WatchdogEnabled: is("WATCHDOG_ENABLED", "false"),
		FallbackEnabled: is("FALLBACK_ENABLED", "true"),
		PreviewFPS:      envInt(get, "PREVIEW_FPS", 5, 1, 15),
		PreviewWidth:    envInt(get, "PREVIEW_WIDTH", 960, 320, 1920),
		PreviewQuality:  envInt(get, "PREVIEW_QUALITY", 6, 2, 31),
		PreviewIdle:     time.Duration(envInt(get, "PREVIEW_IDLE_TIMEOUT", 120, 15, 1<<30)) * time.Second,
		PreviewLowCPU:   is("PREVIEW_LOW_CPU", "false"),
		FFmpeg:          ffmpeg,
		YouTubeURL:      envOr(get, "YOUTUBE_URL", "rtmp://a.rtmp.youtube.com/live2"),
		Getenv:          get,
	}
}

// DefaultBind is where the admin page listens when ADMIN_BIND is not set:
// every interface inside Docker (the container's port mapping decides who
// reaches it), this PC only on Windows until the setup wizard opens it up.
func DefaultBind() string {
	if runtime.GOOS == "windows" {
		return "127.0.0.1"
	}
	return "0.0.0.0"
}

func (c Config) env(k, def string) string { return envOr(c.Getenv, k, def) }

// Server is the admin WebUI.
type Server struct {
	Cfg       Config
	Dir       string
	UIFile    []string // admin_ui.html candidates, tried in order
	UI        []byte   // built-in page when no candidate exists
	Secrets   *secrets.Store
	Engine    Broadcast
	Events    *events.Log
	Scenes    *scenes.Library
	Layout    *layout.Store
	Sponsors  *sponsors.Store
	Schedule  *schedule.Scheduler
	Presence  *presence.Engine
	HA        homeassistant.Config
	Facts     *lakefacts.Daemon
	YouTube   *youtube.Service
	Vertical  *vertical.Store
	Relays    *relays.Relays
	Sun       *sun.Resolver
	Weather   func(ctx context.Context) (bool, string) // "Refresh weather"
	Ingest    func(ctx context.Context, url string) any
	Logf      func(string)
	Now       func() time.Time
	PreviewTo string // preview scratch folder

	// BootHadYouTubeKey decides direct vs MediaMTX mode, fixed at boot.
	BootHadYouTubeKey bool

	// Setup wizard (Windows install; see setup.go).
	Wizard WizardHooks

	userMu   sync.RWMutex
	userName string // set by the wizard; Cfg.User otherwise

	encMu     sync.Mutex
	encChoice string // encoder choice in force; read from the settings on first use
	lockout   loginLimiter

	initOnce  sync.Once
	ctx       context.Context
	preview   *Preview
	metrics   *Metrics
	cpu       *cpuSampler
	rtsp      *rtspProbe
	snap      *snapshotter
	ytMu      sync.Mutex
	dayNight  cached
	encoderCs cached
}

type cached struct {
	mu   sync.Mutex
	at   time.Time
	data any
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) log(msg string) {
	if s.Logf != nil {
		s.Logf("[Admin] " + msg)
	}
}

func (s *Server) record(typ, msg, level string) {
	if s.Events != nil {
		s.Events.Record(typ, msg, level)
	}
}

func (s *Server) p(name string) string { return filepath.Join(s.Dir, name) }

func (s *Server) secret(name string) string {
	if s.Secrets == nil {
		return ""
	}
	return s.Secrets.Get(name)
}

func (s *Server) init(ctx context.Context) {
	s.initOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		s.ctx = ctx
		if s.PreviewTo == "" {
			s.PreviewTo = DefaultPreviewDir()
		}
		s.cpu = &cpuSampler{prevProcs: map[int]uint64{}}
		s.rtsp = &rtspProbe{source: func() string { return s.secret("rtsp_source") }, ttl: 5 * time.Second}
		s.snap = &snapshotter{s: s}
		s.preview = newPreview(s)
		s.metrics = &Metrics{s: s}
	})
}

// DefaultPreviewDir keeps preview frames in shared memory where there is one.
func DefaultPreviewDir() string {
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		return "/dev/shm/vantagecam_preview"
	}
	return filepath.Join(os.TempDir(), "vantagecam_preview")
}

// PasswordUsable is false while the admin password is empty or a default.
func (s *Server) PasswordUsable() bool { return !KnownDefaultPasswords[s.secret("admin_pass")] }

// Handler returns the HTTP handler (tests use it directly).
func (s *Server) Handler(ctx context.Context) http.Handler {
	s.init(ctx)
	return http.HandlerFunc(s.serve)
}

// Run listens until ctx ends. The preview's FFmpeg is stopped on the way out.
func (s *Server) Run(ctx context.Context) error {
	h := s.Handler(ctx)
	go s.metrics.Run(ctx)
	go s.preview.reaper(ctx)
	_ = os.MkdirAll(s.PreviewTo, 0o755)
	_ = os.Remove(s.preview.jpg())
	addr := net.JoinHostPort(s.Cfg.Bind, strconv.Itoa(s.Cfg.Port))
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 15 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.log("Admin WebUI listening on " + addr)
	if !s.PasswordUsable() {
		s.log("WARNING: ADMIN_PASS is empty or a known default - the WebUI will refuse all requests until a real password is set.")
	}
	go func() {
		<-ctx.Done()
		s.preview.Stop()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ---------------------------------------------------------------- plumbing

func securityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// strict-origin-when-cross-origin, not no-referrer: YouTube refuses to
	// play an embed whose page sends no Referer (player error 153).
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' data: https://i.ytimg.com; "+
			"style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; "+
			"connect-src 'self'; "+
			"frame-src https://www.youtube-nocookie.com https://www.youtube.com")
}

// toPlain turns typed values into maps and slices so the redactor can walk them.
func toPlain(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var out any
	if dec.Decode(&out) != nil {
		return v
	}
	return out
}

func sendJSON(w http.ResponseWriter, v any, status int) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(redact.Object(toPlain(v)))
	body := strings.TrimSuffix(buf.String(), "\n")
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	securityHeaders(h)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// sendRaw is sendJSON without the credential masking, for the few answers
// that must hand the operator's own camera address back to the wizard.
func sendRaw(w http.ResponseWriter, v any, status int) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	body := strings.TrimSuffix(buf.String(), "\n")
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	securityHeaders(h)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func sendBytes(w http.ResponseWriter, data []byte, ctype string, status int, cache string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if cache == "" {
		cache = "no-store"
	}
	h.Set("Cache-Control", cache)
	securityHeaders(h)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// obj is an ordered-enough JSON object for answers.
type obj = map[string]any

func merge(a obj, more ...obj) obj {
	for _, m := range more {
		for k, v := range m {
			a[k] = v
		}
	}
	return a
}

const lockedPage = "<html><body style='font-family:sans-serif;background:#111;color:#eee;" +
	"display:flex;align-items:center;justify-content:center;height:100vh'>" +
	"<div style='max-width:540px'><h2>&#128274; Admin WebUI is locked</h2>" +
	"<p>Set a real admin password - <code>admin_pass</code> in " +
	"<code>/config/secrets.json</code>, a Docker secret <code>admin_pass</code>, " +
	"or the <code>ADMIN_PASS</code> variable - then restart the container. The " +
	"default/empty password is rejected on purpose.</p></div></body></html>"

func (s *Server) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if !s.PasswordUsable() {
		sendBytes(w, []byte(lockedPage), "text/html; charset=utf-8", 503, "")
		return false
	}
	ip := remoteIP(r)
	if wait := s.lockout.blocked(ip, s.now()); wait > 0 {
		h := w.Header()
		h.Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		sendJSON(w, obj{"error": "too many failed logins - try again later"}, 429)
		return false
	}
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Basic ") {
		good := false
		if dec, err := base64.StdEncoding.DecodeString(hdr[6:]); err == nil {
			user, pass, _ := strings.Cut(string(dec), ":")
			userOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.adminUser())) == 1
			passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(s.secret("admin_pass"))) == 1
			good = userOK && passOK
		}
		if good {
			s.lockout.ok(ip)
			return true
		}
		s.lockout.fail(ip, s.now())
	}
	h := w.Header()
	h.Set("WWW-Authenticate", `Basic realm="VantageCam Admin"`)
	h.Set("Content-Length", "0")
	securityHeaders(h)
	w.WriteHeader(401)
	return false
}

// readBody returns nil when the body is over limit (the caller answers 413
// or 400 as the Python server did).
func readBody(r *http.Request, limit int64) []byte {
	if r.ContentLength > limit {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil
	}
	return data
}

// jsonBody decodes a JSON object body; ok is false (and a 400 sent) when it
// is not valid JSON. An empty body is an empty object.
func jsonBody(w http.ResponseWriter, r *http.Request, limit int64) (obj, bool) {
	data := readBody(r, limit)
	if data == nil {
		data = []byte("{}")
	}
	if strings.TrimSpace(string(data)) == "" {
		data = []byte("{}")
	}
	// Plain float64 numbers: the rule and settings sanitizers expect what
	// encoding/json gives for a file.
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		sendJSON(w, obj{"error": "invalid JSON"}, 400)
		return nil, false
	}
	m, ok := v.(map[string]any)
	if !ok {
		// Python's payload.get on a non-dict raises: an internal error there,
		// a clean 400 here.
		sendJSON(w, obj{"error": "invalid JSON"}, 400)
		return nil, false
	}
	return m, true
}

func q(query url.Values, k, def string) string {
	if v, ok := query[k]; ok && len(v) > 0 && v[0] != "" {
		return v[0]
	}
	return def
}

func qInt(query url.Values, k string, def, lo, hi int) int {
	n, err := strconv.Atoi(q(query, k, strconv.Itoa(def)))
	if err != nil {
		return def
	}
	return max(lo, min(hi, n))
}

func applyRequested(query url.Values) bool {
	switch strings.ToLower(q(query, "apply", "")) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			s.log(fmt.Sprintf("%s %s error: %v", r.Method, r.URL.Path, rec))
			sendJSON(w, obj{"error": "internal error"}, 500)
		}
	}()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.routeGet(w, r)
	case http.MethodPost:
		s.routePost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		sendJSON(w, obj{"error": "method not allowed"}, 405)
	}
}
