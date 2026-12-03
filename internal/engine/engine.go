package engine

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/relays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/rtmprelay"
)

// Timing holds the supervisor's intervals; tests shorten them.
type Timing struct {
	Tick         time.Duration // monitor loop step (1 s)
	StartupCheck time.Duration // how long a new encoder must live to count as started (2 s)
	PauseTick    time.Duration // re-check interval while stopped (2 s)
	FrozenAfter  time.Duration // no progress for this long = frozen (12 s)
	VideoFrozen  time.Duration // frame counter stuck this long = frozen (30 s)
	Warmup       time.Duration // ignore freezes right after start (5 s)
	RelayWait    int           // ticks to wait for MediaMTX to pull the camera (15)
	BackoffUnit  time.Duration // unit of the retry backoffs (1 s)
}

// DefaultTiming matches start.sh.
func DefaultTiming() Timing {
	return Timing{Tick: time.Second, StartupCheck: 2 * time.Second, PauseTick: 2 * time.Second,
		FrozenAfter: 12 * time.Second, VideoFrozen: 30 * time.Second, Warmup: 5 * time.Second,
		RelayWait: 15, BackoffUnit: time.Second}
}

// Hooks let not-yet-ported or optional parts plug in.
type Hooks struct {
	// PrepareOverlays runs before every encoder launch (scenes init, etc.).
	PrepareOverlays func()
	// EnsureFallback makes sure the BRB image exists.
	EnsureFallback func(path string, w, h int) error
	// IngestDiagnosis explains a refused publish layer by layer.
	IngestDiagnosis func() []string
	// Background starts the overlay managers once the overlay files exist
	// (start.sh's "background managers"). It must return promptly.
	Background func(ctx context.Context)
}

// Engine supervises the broadcast.
type Engine struct {
	Cfg    Config
	Files  Files
	Relays *relays.Relays
	Relay  *rtmprelay.Relay
	Events *events.Log
	Layout *layout.Store
	Runner Runner
	Health Health
	Probe  func(ctx context.Context, args []string) (string, error) // runs an FFmpeg probe
	Logf   func(string)
	Timing Timing
	Hooks  Hooks

	// state
	mu               sync.Mutex
	facts            relays.Facts
	output           pipeline.Output
	encMu            sync.RWMutex // backends, backendIdx
	backends         []pipeline.Backend
	backendIdx       int
	pendingEnc       atomic.Pointer[string] // encoder choice waiting for the next launch
	vaapiQVBR        bool
	composite        pipeline.Composite
	compositeDecided bool
	ceiling          pipeline.Composite
	camW, camH       int
	mode             string // normal | fallback
	lastExit         time.Time
	startupFails     int
	outputFails      int
	cur              Proc
	lastSimCount     int
	pub              atomic.Pointer[published]
	comp             atomic.Pointer[published]
}

// published is the broadcast encoder as other goroutines (the watchdog,
// the WebUI) see it.
type published struct {
	p       Proc
	started time.Time
}

func (e *Engine) log(format string, a ...any) {
	if e.Logf != nil {
		e.Logf(redact.Redact(fmt.Sprintf(format, a...)))
	}
}

func (e *Engine) event(typ, level, msg string) {
	if e.Events != nil {
		e.Events.Record(typ, msg, level)
	}
}

// sleep waits d, returning false early when ctx ends.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func alive(p Proc) bool {
	if p == nil {
		return false
	}
	select {
	case <-p.Done():
		return false
	default:
		return true
	}
}

func (e *Engine) paused() bool { return exists(e.Files.Paused()) }

func (e *Engine) sceneOnAir() bool { return readTrim(e.Files.Program(), "live") != "live" }

func (e *Engine) backend() pipeline.Backend {
	e.encMu.RLock()
	defer e.encMu.RUnlock()
	if e.backendIdx < len(e.backends) {
		return e.backends[e.backendIdx]
	}
	return pipeline.X264
}

func (e *Engine) setStreamMode(m string) { _ = writeAtomic(e.Files.StreamMode(), []byte(m+"\n")) }

func (e *Engine) state(phase string, attempt int, next int64, reason string) {
	e.Files.WriteState(SupervisorState{Phase: phase, Attempt: attempt, NextRetryAt: next,
		Reason: redact.Redact(reason), Mode: e.mode})
}

// ---------------------------------------------------------------------------
// Waiting and pacing
// ---------------------------------------------------------------------------

// waitOrNudge sleeps up to d, returning false early when the operator stops
// the broadcast or asks for a retry.
func (e *Engine) waitOrNudge(ctx context.Context, d time.Duration) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if e.paused() {
			return false
		}
		if exists(e.Files.RetryNow()) {
			_ = os.Remove(e.Files.RetryNow())
			e.log("[Control] Retry requested by operator - skipping the remaining wait.")
			return false
		}
		if !sleep(ctx, min(e.Timing.Tick, time.Until(end))) {
			return false
		}
	}
	return true
}

// honorRestartHold waits out a watchdog backoff (restart_hold holds an epoch
// time). Deleting the file cancels the wait.
func (e *Engine) honorRestartHold(ctx context.Context) {
	until := e.Files.holdUntil()
	now := time.Now().Unix()
	if until <= now {
		_ = os.Remove(e.Files.RestartHold())
		return
	}
	wait := min(until-now, 900)
	e.log("[Watchdog] Honoring restart hold: waiting %ds before respawning FFmpeg.", wait)
	e.log("[Watchdog] Cancel it any time by deleting %s (or 'Retry Now' in the WebUI)", e.Files.RestartHold())
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for exists(e.Files.RestartHold()) && time.Now().Before(deadline) {
		if !sleep(ctx, 2*e.Timing.Tick) {
			return
		}
	}
	if !exists(e.Files.RestartHold()) {
		e.log("[Watchdog] Restart hold cancelled - respawning now.")
	}
	_ = os.Remove(e.Files.RestartHold())
}

func (e *Engine) noteExit() { e.lastExit = time.Now() }

// settle gives the ingest a moment to drop the previous session before the
// next encoder publishes with the same key.
func (e *Engine) settle(ctx context.Context) {
	if e.lastExit.IsZero() {
		return
	}
	need := time.Duration(e.Cfg.ReconnectSettle) * e.Timing.BackoffUnit
	if since := time.Since(e.lastExit); since < need {
		sleep(ctx, need-since)
	}
}

// ---------------------------------------------------------------------------
// Facts, output, overlays
// ---------------------------------------------------------------------------

// refreshFacts re-renders the relays (picking up a camera URL or key
// replaced in the WebUI) and points the RTMP relay at the destinations.
func (e *Engine) refreshFacts() {
	f, err := e.Relays.Render()
	if err != nil {
		e.log("[init] ERROR: could not render the relay configuration (%v)", err)
		return
	}
	e.mu.Lock()
	e.facts = f
	e.mu.Unlock()
	if e.Relay != nil {
		e.Relay.Reconcile(f.Destinations)
	}
	if len(f.Skipped) > 0 {
		e.log("[Relay] WARNING: skipped destination(s) that are not rtmp:// or rtmps:// URLs: %s", strings.Join(f.Skipped, " "))
	}
	e.output = pipeline.BuildOutput(f.YouTubeLocalURL, f.SimulcastLocalURLs)
	if n := len(f.SimulcastLocalURLs); n > 0 && n != e.lastSimCount {
		e.log("Simulcast enabled: YouTube + %d additional destination(s)", n)
	}
	e.lastSimCount = len(f.SimulcastLocalURLs)
}

// Facts returns the current relay facts.
func (e *Engine) Facts() relays.Facts {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.facts
}

// overlays builds the overlay list from the layout on disk. FFmpeg fixes its
// filter graph at launch, so this runs before every launch: "Save & Apply"
// in the WebUI restarts the encoder precisely so it picks new positions up.
func (e *Engine) overlays() ([]pipeline.Overlay, layout.Layout) {
	if e.Hooks.PrepareOverlays != nil {
		e.Hooks.PrepareOverlays()
	}
	l := e.Layout.Sync()
	var out []pipeline.Overlay
	// Scene layer first: a full-frame image swapped atomically to take an
	// away card to air. Sponsors and weather still draw on top of it.
	if st, err := os.Stat(e.Files.SceneLayer()); err == nil && st.Size() > 0 {
		out = append(out, pipeline.Overlay{List: e.Files.SceneLayer(), W: layout.CanvasW, H: layout.CanvasH})
	} else {
		e.log("[Scenes] scene layer unavailable - on-air switching disabled this run")
	}
	add := func(slot, list string, extra bool) {
		b := l[slot]
		if b.Enabled && extra {
			out = append(out, pipeline.Overlay{List: list, X: b.X, Y: b.Y, W: b.W, H: b.H})
		}
	}
	add("tl", e.Files.AdListTL(), true)
	add("tr", e.Files.AdListTR(), true)
	add("weather", e.Files.WeatherList(), e.Cfg.WeatherEnabled)
	facts := false
	if st, err := os.Stat(e.Files.FactsList()); err == nil && st.Size() > 0 {
		facts = true
	}
	add("facts", e.Files.FactsList(), facts)
	return out, l
}

func layoutSummary(l layout.Layout) string {
	var parts []string
	for _, s := range []struct{ slot, name string }{{"tl", "TL"}, {"tr", "TR"}, {"weather", "Weather"}, {"facts", "Facts"}} {
		b := l[s.slot]
		off := ""
		if !b.Enabled {
			off = " (off)"
		}
		parts = append(parts, fmt.Sprintf("%s %dx%d@%d,%d%s", s.name, b.W, b.H, b.X, b.Y, off))
	}
	return strings.Join(parts, " | ")
}

func (e *Engine) settings() pipeline.Settings {
	return pipeline.Settings{
		Backend: e.backend(), Composite: e.composite,
		VAAPIDevice: e.Cfg.VAAPIDevice, ScalingMode: e.Cfg.ScalingMode, CamW: e.camW, CamH: e.camH,
		OutW: e.Cfg.YouTubeWidth, OutH: e.Cfg.YouTubeHeight, BitrateK: e.Cfg.YouTubeBitrateK,
		Quality: e.Cfg.YouTubeQuality, VAAPIQVBR: e.vaapiQVBR,
		SoftwarePreset: e.Cfg.SoftwarePreset, SoftwareCRF: e.Cfg.SoftwareCRF,
		KeyframeSeconds: e.Cfg.KeyframeSeconds, LocalBitrate: e.Cfg.VideoBitrate, LocalFPS: e.Cfg.VideoFPS,
	}
}

// audioMode reads audio_mode, falling back to muted when music has no files.
func (e *Engine) audioMode() string {
	m := readTrim(e.Files.AudioMode(), pipeline.AudioMuted)
	if m == pipeline.AudioMusic {
		n, _ := MusicPlaylist(e.Files.MusicDir(), e.Files.MusicPlaylist())
		if n == 0 {
			e.log("[Music] No music files available, falling back to muted")
			return pipeline.AudioMuted
		}
		e.log("[Music] Found %d unique MP3 file(s) in playlist", n)
	}
	switch m {
	case pipeline.AudioMuted, pipeline.AudioUnmuted, pipeline.AudioMusic:
		return m
	}
	return pipeline.AudioMuted
}

func (e *Engine) describeComposite() string {
	b := e.backend()
	switch {
	case e.composite == pipeline.CompositeGPU:
		return fmt.Sprintf("Camera decode + scale + overlays on the GPU (%s)", b.Label())
	case e.composite == pipeline.CompositeHWDec && b.IsHardware():
		return fmt.Sprintf("Camera decode on the GPU, overlays on the CPU, encode on %s", b.Label())
	}
	return fmt.Sprintf("Camera decode on the CPU, encode on %s", b.Label())
}

func (e *Engine) writeEncoderMode() {
	// The Python WebUI knows "vaapi" and "software"; other backends show by name.
	m := string(e.backend())
	if m == string(pipeline.X264) {
		m = "software"
	}
	_ = writeAtomic(e.Files.EncoderMode(), []byte(m+"\n"))
}

func (e *Engine) writePID(p Proc) {
	if p != nil {
		_ = writeAtomic(e.Files.PID(), []byte(strconv.Itoa(p.PID())+"\n"))
		e.pub.Store(&published{p: p, started: time.Now()})
	}
}

// Encoder reports the broadcast encoder: whether it runs, since when, and
// its last progress. Safe from any goroutine.
func (e *Engine) Encoder() (running bool, started time.Time, prog Progress) {
	cur := e.pub.Load()
	if cur == nil || !alive(cur.p) {
		return false, time.Time{}, Progress{}
	}
	return true, cur.started, cur.p.Progress()
}

// StopEncoder stops the broadcast encoder politely (the watchdog's restart:
// it writes restart_hold first, and the supervisor honours it before the
// relaunch). Safe from any goroutine.
func (e *Engine) StopEncoder() {
	if cur := e.pub.Load(); cur != nil && alive(cur.p) {
		e.log("[Watchdog] Stopping FFmpeg (PID %d) for a managed restart", cur.p.PID())
		cur.p.Stop(8 * time.Second)
	}
}
