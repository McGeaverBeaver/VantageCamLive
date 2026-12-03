package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	vantagecamlive "github.com/McGeaverBeaver/VantageCamLive"
	"github.com/McGeaverBeaver/VantageCamLive/internal/admin"
	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/homeassistant"
	"github.com/McGeaverBeaver/VantageCamLive/internal/ingest"
	"github.com/McGeaverBeaver/VantageCamLive/internal/lakefacts"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/mqtt"
	"github.com/McGeaverBeaver/VantageCamLive/internal/notify"
	"github.com/McGeaverBeaver/VantageCamLive/internal/overlays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/presence"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/relays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/rtmprelay"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/schedule"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
	"github.com/McGeaverBeaver/VantageCamLive/internal/vertical"
	"github.com/McGeaverBeaver/VantageCamLive/internal/watchdog"
	"github.com/McGeaverBeaver/VantageCamLive/internal/weather"
	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// logger prints timestamped, redacted lines like start.sh's log().
func logger(w io.Writer) func(string) {
	return func(line string) {
		fmt.Fprintf(w, "[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), redact.Redact(line))
	}
}

// runEngine is `vantagecam run`: the whole broadcast in one process, until
// Ctrl+C or SIGTERM.
func runEngine(store *secrets.Store, stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runEngineCtx(ctx, store, stdout)
}

// runEngineCtx runs the broadcast until ctx ends (the Windows service cancels
// it when Windows stops the service).
func runEngineCtx(ctx context.Context, store *secrets.Store, stdout io.Writer) int {
	logf := logger(stdout)
	logf(fmt.Sprintf("VantageCam Live %s starting", Version))

	// Secrets still passed as plain environment variables move into the
	// store, then leave this process's environment so no child inherits them.
	// The Windows setup wizard creates the admin login itself.
	store.NoGeneratedPassword = admin.WizardDefault()
	if ok, unset := store.Migrate(logf); ok {
		for _, k := range unset {
			_ = os.Unsetenv(k)
		}
	}

	dir := paths.ConfigDir()
	files := engine.Files{Dir: dir}
	rel := &relays.Relays{Store: store, Opt: relays.OptionsFromEnv()}
	cfg := engine.ConfigFromEnv()
	e := &engine.Engine{
		Cfg:    cfg,
		Files:  files,
		Relays: rel,
		Relay:  rtmprelay.New(logf),
		Events: events.Default(),
		Layout: layout.Default(),
		Runner: &engine.ExecRunner{Binary: cfg.FFmpeg, ProgressFile: files.Progress(), LogFile: files.FFmpegLog(), Logf: logf},
		Logf:   logf,
	}
	_, ingestHost, ingestPort := engine.ParseIngest(cfg.YouTubeURL)
	e.Health = &engine.NetHealth{
		CameraAddr:  func() (string, int) { f := e.Facts(); return f.RTSPHost, f.RTSPPort },
		RelayOn:     func() bool { return e.Facts().CameraRelay },
		RelayURL:    fmt.Sprintf("rtsp://127.0.0.1:%d/%s", relays.RTSPPort, relays.CameraPath),
		IngestHost:  ingestHost,
		IngestPort:  ingestPort,
		FFprobe:     cfg.FFprobe,
		CameraInput: func() string { return e.Facts().CameraInputURL },
	}
	e.Hooks.IngestDiagnosis = func() []string {
		return ingest.Prober{}.Probe(ctx, cfg.YouTubeURL).Lines()
	}
	if store.Get("youtube_key") != "" {
		// Preflight: name a blocked port or broken TLS path explicitly
		// instead of FFmpeg's generic "I/O error". Never delays the stream.
		go func() {
			for _, l := range (ingest.Prober{}).Probe(ctx, cfg.YouTubeURL).Lines() {
				logf(l)
			}
		}()
	}
	pt := wireOverlays(e, store, dir, logf)
	if strings.ToLower(envDefault("ADMIN_WEBUI_ENABLED", "true")) == "true" {
		srv := newAdmin(e, store, rel, pt, dir, cfg, logf)
		go func() {
			if err := srv.Run(ctx); err != nil {
				logf("[Admin] WebUI could not start: " + err.Error())
			}
		}()
	} else {
		logf("[Admin] Admin WebUI disabled (ADMIN_WEBUI_ENABLED=false)")
	}
	audio := &admin.AudioAPI{Dir: dir, Key: func() string { return store.Get("audio_api_key") }, Engine: e, Logf: logf}
	go func() {
		if err := audio.Run(ctx); err != nil {
			logf("[Audio API] could not start: " + err.Error())
		}
	}()
	if os.Getenv("UPNP_PORT_MAP") == "true" {
		go keepPortForward(ctx, logf)
	}
	if wd := newWatchdog(store, e, dir, logf); wd != nil {
		logf("--- Starting Self-Healing Watchdog ---")
		go wd.Run(ctx)
	}
	if err := e.Run(ctx); err != nil {
		logf("ERROR: " + err.Error())
		return 1
	}
	logf("Shutting down...")
	return 0
}

// wireOverlays connects the scenes library (BRB card and the on-air layer)
// and the background overlay loops: sponsors, weather and alerts, and the
// sunrise/sunset switch.
func wireOverlays(e *engine.Engine, store *secrets.Store, dir string, logf func(string)) *parts {
	lf := func(format string, a ...any) { logf(fmt.Sprintf(format, a...)) }
	lib := &scenes.Library{Dir: dir, Location: os.Getenv("WEATHER_LOCATION")}
	wx := &weather.Service{Cfg: weather.ConfigFromEnv(), IconDir: filepath.Join(dir, "weather_icons"), Logf: logf}
	e.Hooks.PrepareOverlays = func() {
		if _, err := lib.Init(); err != nil {
			lf("[Scenes] %v", err)
		}
	}
	e.Hooks.EnsureFallback = func(path string, w, h int) error {
		// Scenes own the BRB artwork, so the operator can restyle it; the
		// built-in card stays as the safety net.
		if _, err := lib.Init(); err == nil {
			if st, err := os.Stat(path); err == nil && st.Size() > 0 {
				return nil
			}
		}
		logf("[Scenes] Scene render unavailable - using the built-in BRB card")
		return wx.Fallback(path, w, h, "")
	}
	facts := newFacts(store, e, dir)
	sr := &sun.Resolver{Cfg: sun.ConfigFromEnv(), Dir: dir}
	m := &overlays.Manager{
		Cfg:      overlays.ConfigFromEnv(),
		Files:    e.Files,
		Layout:   e.Layout,
		Sponsors: &sponsors.Store{Dir: dir},
		Sun:      sr,
		Weather:  wx,
		Logf:     lf,
		Event: func(typ, msg, level string) {
			if e.Events != nil {
				e.Events.Record(typ, msg, level)
			}
		},
	}
	record := func(typ, msg, level string) {
		if e.Events != nil {
			e.Events.Record(typ, msg, level)
		}
	}
	pt := &parts{lib: lib, sun: sr, overlays: m, facts: facts,
		sched: &schedule.Scheduler{Dir: dir, Scenes: lib, Sun: sr, Logf: logf, Event: record},
		rules: &presence.Engine{Dir: dir, Scenes: lib, Logf: logf, Event: record},
		ha:    homeassistant.ConfigFromEnv(store.Get("ha_token"))}
	e.Hooks.Background = func(ctx context.Context) {
		if sr.Cfg.Source == "sun" {
			mode, source := sr.WriteMode(ctx)
			lf("Day/night source: sunrise-sunset (currently %s (%s))", mode, source)
		} else {
			lf("Day/night source: fixed clock (%d:00-%d:00)", sr.Cfg.DayStartHour, sr.Cfg.DayEndHour)
		}
		go m.Run(ctx)
		// Lake Facts card: transparent until the daemon has something to show
		if err := facts.Init(); err != nil {
			lf("[Facts] could not create the blank card (%v)", err)
		}
		go facts.Run(ctx)
		startAutomation(ctx, e, store, pt, dir, logf)
	}
	return pt
}

// parts are the pieces the background loops and the admin page share.
type parts struct {
	lib      *scenes.Library
	sun      *sun.Resolver
	overlays *overlays.Manager
	facts    *lakefacts.Daemon
	sched    *schedule.Scheduler
	rules    *presence.Engine
	ha       homeassistant.Config
}

// startAutomation runs the scene scheduler and, when configured, the Home
// Assistant connector (which drives the presence rules) and the MQTT bridge.
// Each is supervised: a panic is logged and the loop restarts after 15 s,
// and none of them can stop the stream.
func startAutomation(ctx context.Context, e *engine.Engine, store *secrets.Store, pt *parts, dir string, logf func(string)) {
	lib, sched, rules := pt.lib, pt.sched, pt.rules
	go supervise(ctx, "[Schedule] scheduler", logf, sched.Run)

	if ha := pt.ha; ha.Configured() {
		logf(fmt.Sprintf("--- Starting Home Assistant connector (%s) ---", ha.URL))
		b := &homeassistant.Bridge{Cfg: ha, Dir: dir, Events: e.Events, Logf: logf,
			Tick: func() { rules.Tick() }}
		go supervise(ctx, "[HA] connector", logf, b.Run)
	}
	if mc := mqtt.ConfigFromEnv(store.Get("mqtt_pass")); mc.Configured() {
		logf(fmt.Sprintf("--- Starting MQTT bridge (broker %s:%d) ---", mc.Host, mc.Port))
		cam := &mqtt.CameraProbe{URL: func() string { return store.Get("rtsp_source") }}
		b := &mqtt.Bridge{Cfg: mc, Scenes: lib, Events: e.Events, Logf: logf,
			Health: func() mqtt.Health { return encoderHealth(e, cam) }}
		go supervise(ctx, "[MQTT] bridge", logf, b.Run)
	}
}

// encoderHealth is the MQTT health sensors, from the engine's own state.
func encoderHealth(e *engine.Engine, cam *mqtt.CameraProbe) mqtt.Health {
	running, _, _ := e.Encoder()
	_, err := os.Stat(e.Files.Paused())
	broadcasting := running && err != nil
	mode, _ := os.ReadFile(e.Files.StreamMode())
	fallback := strings.TrimSpace(string(mode)) == "fallback"
	return mqtt.Health{"camera_reachable": cam.Reachable(time.Now()), "encoder_running": &running,
		"broadcasting": &broadcasting, "fallback_active": &fallback}
}

// supervise runs fn until ctx ends; a panic is logged and fn restarts in 15 s.
func supervise(ctx context.Context, name string, logf func(string), fn func(context.Context)) {
	for ctx.Err() == nil {
		crashed := func() (crashed bool) {
			defer func() {
				if r := recover(); r != nil {
					logf(fmt.Sprintf("%s crashed (%v) - restarting in 15s", name, r))
					crashed = true
				}
			}()
			fn(ctx)
			return false
		}()
		if !crashed {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second):
		}
	}
}

func envDefault(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

// newAdmin builds the admin WebUI on the engine's own parts.
func newAdmin(e *engine.Engine, store *secrets.Store, rel *relays.Relays, pt *parts, dir string,
	cfg engine.Config, logf func(string)) *admin.Server {
	exe, _ := os.Executable()
	return &admin.Server{
		Cfg:      admin.ConfigFromEnv(cfg.FFmpeg),
		Dir:      dir,
		UIFile:   []string{"/admin_ui.html", filepath.Join(filepath.Dir(exe), "admin_ui.html")},
		UI:       vantagecamlive.AdminUI,
		Secrets:  store,
		Engine:   e,
		Events:   e.Events,
		Scenes:   pt.lib,
		Layout:   e.Layout,
		Sponsors: &sponsors.Store{Dir: dir},
		Schedule: pt.sched,
		Presence: pt.rules,
		HA:       pt.ha,
		Facts:    pt.facts,
		YouTube:  youTubeService(store, e, dir),
		Vertical: &vertical.Store{Dir: dir, RuntimeDir: rel.Opt.RuntimeDir, Secrets: store},
		Relays:   rel,
		Sun:      pt.sun,
		Weather:  pt.overlays.RefreshNow,
		Ingest: func(ctx context.Context, url string) any {
			return ingest.Prober{}.Probe(ctx, url)
		},
		Logf:              logf,
		BootHadYouTubeKey: store.Get("youtube_key") != "",
		Wizard:            wizardHooks(cfg, exe),
	}
}

// newFacts builds the Lake Facts & Trivia daemon (idle until enabled in
// the WebUI) and its chat game.
func newFacts(store *secrets.Store, e *engine.Engine, dir string) *lakefacts.Daemon {
	fs := &lakefacts.Store{Dir: dir, APIKey: func() string { return store.Get("gemini_api_key") },
		Logf: func(l string) { e.Logf(l) }}
	// YouTube credentials are read on every call, so setting them in the
	// WebUI later turns the chat game on without a restart.
	yt := lakefacts.ServiceChat{Service: youTubeService(store, e, dir)}
	return &lakefacts.Daemon{Store: fs, Layout: e.Layout, Gemini: &lakefacts.Gemini{Store: fs},
		Game: &lakefacts.Game{Store: fs, YT: yt}}
}

// YouTubeService is the API client and the snapshot cache shared with the
// WebUI. Credentials are read on every call, so WebUI changes apply at once.
func youTubeService(store *secrets.Store, e *engine.Engine, dir string) *youtube.Service {
	vs := &vertical.Store{Dir: dir, Secrets: store}
	return &youtube.Service{
		Client: &youtube.Client{Creds: func() youtube.Credentials {
			return youtube.Credentials{ClientID: os.Getenv("YOUTUBE_CLIENT_ID"),
				ClientSecret: store.Get("youtube_client_secret"), RefreshToken: store.Get("youtube_refresh_token")}
		}},
		SnapshotFile:  filepath.Join(dir, "youtube_snapshot.json"),
		MaxAge:        youtube.PollSecondsFromEnv(),
		HealthyMaxAge: youtube.HealthyPollFromEnv(),
		StreamKey:     func() string { return store.Get("youtube_key") },
		VerticalKey:   vs.ActiveKey,
		FollowPrivacy: vs.FollowPrivacy,
		Record: func(kind, message string) {
			if e.Events != nil {
				e.Events.Record(kind, message, "info")
			}
		},
	}
}

// newWatchdog builds the watchdog when it is enabled and there is a YouTube
// key to watch (as start.sh did).
func newWatchdog(store *secrets.Store, e *engine.Engine, dir string, logf func(string)) *watchdog.Watchdog {
	cfg := watchdog.ConfigFromEnv()
	if !cfg.Enabled || store.Get("youtube_key") == "" {
		return nil
	}
	return &watchdog.Watchdog{
		Cfg:     cfg,
		Dir:     dir,
		API:     watchdog.ServiceAPI{Service: youTubeService(store, e, dir)},
		Encoder: engineEncoder{e},
		Discord: &notify.Discord{URL: func() string { return store.Get("discord_webhook_url") },
			UserID: cfg.DiscordUserID, Logf: logf},
		Events:    e.Events,
		Logf:      logf,
		LogFile:   filepath.Join(dir, "watchdog.log"),
		CameraURL: func() string { return store.Get("rtsp_source") },
		CameraProbe: func(ctx context.Context) string {
			// Through the credential-free relay, like every other probe
			_, err := engine.RunCapture(ctx, 15*time.Second, e.Cfg.FFprobe, "-v", "quiet", "-rtsp_transport", "tcp",
				"-timeout", "5000000", "-i", e.Facts().CameraInputURL, "-show_entries", "stream=codec_type", "-of", "json")
			var notFound *exec.Error
			switch {
			case errors.As(err, &notFound):
				return watchdog.Unknown
			case err != nil:
				logf("[Watchdog] RTSP ffprobe check: UNREACHABLE - " + err.Error())
				return watchdog.Unreachable
			}
			logf("[Watchdog] RTSP ffprobe check: HEALTHY - stream accessible")
			return watchdog.Healthy
		},
	}
}

// engineEncoder shows the engine's broadcast encoder to the watchdog.
type engineEncoder struct{ e *engine.Engine }

func (a engineEncoder) EncoderInfo() watchdog.EncoderInfo {
	running, started, prog := a.e.Encoder()
	return watchdog.EncoderInfo{Running: running, Started: started, ProgressAt: prog.Updated, Frame: prog.Frame}
}

func (a engineEncoder) StopEncoder() { a.e.StopEncoder() }
