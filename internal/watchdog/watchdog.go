package watchdog

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/notify"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// EncoderInfo describes the broadcast encoder the engine runs.
type EncoderInfo struct {
	Running    bool
	Started    time.Time
	ProgressAt time.Time // last FFmpeg progress block (zero before the first)
	Frame      string
}

// Encoder is the engine as the watchdog sees it.
type Encoder interface {
	EncoderInfo() EncoderInfo
	// StopEncoder stops the encoder politely. The engine relaunches it after
	// honouring restart_hold, which the watchdog writes first.
	StopEncoder()
}

// API is the part of the YouTube service the watchdog uses.
type API interface {
	Configured() bool
	Snapshot(ctx context.Context, maxAge time.Duration) youtube.Snapshot
	Invalidate()
	AccessToken(ctx context.Context) (string, error)
	ActiveBroadcast(ctx context.Context) (*youtube.Broadcast, error)
	GetBroadcast(ctx context.Context, id string) (*youtube.Broadcast, error)
	ListBroadcasts(ctx context.Context, status string, n int) ([]youtube.Broadcast, error)
	InsertBroadcast(ctx context.Context, nb youtube.NewBroadcast) (*youtube.Broadcast, error)
	BindBroadcast(ctx context.Context, broadcastID, streamID string) (*youtube.Broadcast, error)
	CopyThumbnail(ctx context.Context, fromURL, toVideoID string) error
	Transition(ctx context.Context, id, status string) (string, error)
	SetPrivacy(ctx context.Context, id, privacy string) (string, error)
}

// ServiceAPI adapts *youtube.Service to API.
type ServiceAPI struct{ *youtube.Service }

func (s ServiceAPI) Configured() bool { return s.Client.Configured() }
func (s ServiceAPI) AccessToken(ctx context.Context) (string, error) {
	return s.Client.AccessToken(ctx)
}
func (s ServiceAPI) ActiveBroadcast(ctx context.Context) (*youtube.Broadcast, error) {
	key := ""
	if s.StreamKey != nil {
		key = s.StreamKey()
	}
	main, _, err := s.Client.ActiveBroadcasts(ctx, key)
	return main, err
}
func (s ServiceAPI) GetBroadcast(ctx context.Context, id string) (*youtube.Broadcast, error) {
	return s.Client.GetBroadcast(ctx, id)
}
func (s ServiceAPI) ListBroadcasts(ctx context.Context, status string, n int) ([]youtube.Broadcast, error) {
	return s.Client.ListBroadcasts(ctx, status, n)
}
func (s ServiceAPI) InsertBroadcast(ctx context.Context, nb youtube.NewBroadcast) (*youtube.Broadcast, error) {
	return s.Client.InsertBroadcast(ctx, nb)
}
func (s ServiceAPI) BindBroadcast(ctx context.Context, b, st string) (*youtube.Broadcast, error) {
	return s.Client.BindBroadcast(ctx, b, st)
}
func (s ServiceAPI) CopyThumbnail(ctx context.Context, from, to string) error {
	return s.Client.CopyThumbnail(ctx, from, to)
}
func (s ServiceAPI) Transition(ctx context.Context, id, status string) (string, error) {
	return s.Client.Transition(ctx, id, status)
}
func (s ServiceAPI) SetPrivacy(ctx context.Context, id, p string) (string, error) {
	return s.Client.SetPrivacy(ctx, id, p)
}

// Camera health verdicts.
const (
	Healthy     = "healthy"
	Unreachable = "unreachable"
	Unknown     = "unknown"
)

// Watchdog runs the loop. Fields other than Cfg, Dir, API and Encoder are
// optional.
type Watchdog struct {
	Cfg     Config
	Dir     string // config dir with stream_paused, stream_mode, restart_hold
	API     API
	Encoder Encoder
	Discord *notify.Discord
	Events  *events.Log
	Logf    func(string) // receives "[Watchdog] ..." lines
	LogFile string       // watchdog.log (WebUI log viewer)

	// CameraURL is the camera's RTSP URL (host/port for TCP checks, masked
	// in logs); CameraProbe checks the stream itself (ffprobe through the
	// relay) and returns Healthy, Unreachable or Unknown.
	CameraURL   func() string
	CameraProbe func(ctx context.Context) string
	// TCPCheck defaults to a 10 s dial.
	TCPCheck func(ctx context.Context, host string, port int) error
	HTTP     *http.Client // status URL fallback

	// Clock (tests substitute both)
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) bool
	Rand  func() float64

	st        State
	lastFrame string
	ctx       context.Context
}

func (w *Watchdog) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watchdog) sleep(d time.Duration) bool {
	if w.Sleep != nil {
		return w.Sleep(w.ctx, d)
	}
	if d <= 0 {
		return w.ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *Watchdog) file(name string) string { return filepath.Join(w.Dir, name) }

func (w *Watchdog) logf(format string, a ...any) {
	line := redact.Redact(fmt.Sprintf(format, a...))
	if w.Logf != nil {
		w.Logf("[Watchdog] " + line)
	}
	if w.LogFile != "" {
		appendLog(w.LogFile, fmt.Sprintf("[%s] [Watchdog] %s\n", time.Now().Format("2006-01-02 15:04:05"), line))
	}
}

func (w *Watchdog) debugf(format string, a ...any) {
	if w.Cfg.Verbose {
		w.logf(format, a...)
	}
}

// appendLog appends and keeps the file under 5 MB (the last 2 MB survive).
func appendLog(path, line string) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > 5<<20 {
		if data, err := os.ReadFile(path); err == nil {
			tail := data[len(data)-2<<20:]
			if i := strings.IndexByte(string(tail), '\n'); i >= 0 {
				tail = tail[i+1:]
			}
			_ = os.WriteFile(path, tail, 0o644)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func (w *Watchdog) event(typ, msg, level string) {
	if w.Events != nil {
		w.Events.Record(typ, msg, level)
	}
}

func (w *Watchdog) banner() { w.logf("%s", strings.Repeat("=", 50)) }

// ---- local state ----------------------------------------------------------

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (w *Watchdog) paused() bool { return exists(w.file("stream_paused")) }

func (w *Watchdog) fallbackMode() bool {
	data, err := os.ReadFile(w.file("stream_mode"))
	return err == nil && strings.TrimSpace(string(data)) == "fallback"
}

// isleep sleeps up to d, returning false early when the operator stops the
// broadcast meanwhile, so a Stop never waits out a 15-minute backoff.
func (w *Watchdog) isleep(d time.Duration) bool {
	deadline := w.now().Add(d)
	for {
		if w.paused() || w.ctx.Err() != nil {
			return false
		}
		left := deadline.Sub(w.now())
		if left <= 0 {
			return true
		}
		if !w.sleep(min(time.Second, left)) {
			return false
		}
	}
}

func (w *Watchdog) encoder() EncoderInfo {
	if w.Encoder == nil {
		return EncoderInfo{}
	}
	return w.Encoder.EncoderInfo()
}

func (w *Watchdog) encoderRunning() bool { return w.encoder().Running }

// encoderAge is how long the current encoder has run (false: none running).
func (w *Watchdog) encoderAge() (time.Duration, bool) {
	e := w.encoder()
	if !e.Running {
		return 0, false
	}
	return max(0, w.now().Sub(e.Started)), true
}

// progress: nil = unknown, true = frames advancing, false = stalled.
func (w *Watchdog) progress() *bool {
	e := w.encoder()
	if !e.Running {
		return nil
	}
	ok, stalled := true, false
	last := e.ProgressAt
	if last.IsZero() {
		last = e.Started
	}
	age := w.now().Sub(last)
	if age > 60*time.Second {
		w.logf("Progress is %.0fs old - FFmpeg may be stalled", age.Seconds())
		return &stalled
	}
	if e.Frame != "" {
		if e.Frame == w.lastFrame && age > 10*time.Second {
			w.logf("FFmpeg stalled at frame %s", e.Frame)
			return &stalled
		}
		w.lastFrame = e.Frame
		w.debugf("FFmpeg progress: frame=%s, age=%.1fs", e.Frame, age.Seconds())
	}
	return &ok
}

// locallyHealthy: an encoder runs and its frames advance.
func (w *Watchdog) locallyHealthy() bool {
	if !w.encoderRunning() {
		return false
	}
	p := w.progress()
	return p == nil || *p
}

func (w *Watchdog) writeHold(until time.Time) {
	if err := os.WriteFile(w.file("restart_hold"), []byte(strconv.FormatInt(until.Unix(), 10)), 0o644); err != nil {
		w.logf("Could not write restart hold file: %v", err)
	}
}

func (w *Watchdog) clearHold() { _ = os.Remove(w.file("restart_hold")) }

// ---- camera ---------------------------------------------------------------

func (w *Watchdog) cameraURL() string {
	if w.CameraURL == nil {
		return ""
	}
	return w.CameraURL()
}

func (w *Watchdog) cameraTCP() string {
	src := w.cameraURL()
	if src == "" {
		w.logf("RTSP_SOURCE not configured - skipping RTSP health check")
		return Unknown
	}
	if !w.Cfg.RTSPCheck {
		return Unknown
	}
	host, port := secrets.RTSPHostPort(src)
	if host == "" {
		return Unknown
	}
	w.logf("Checking RTSP source: %s (%s:%d)", redact.MaskRTSPURL(src), host, port)
	check := w.TCPCheck
	if check == nil {
		check = func(ctx context.Context, h string, p int) error {
			d := net.Dialer{Timeout: 10 * time.Second}
			c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(h, strconv.Itoa(p)))
			if err == nil {
				c.Close()
			}
			return err
		}
	}
	if err := check(w.ctx, host, port); err != nil {
		w.logf("RTSP source UNREACHABLE - TCP connection to %s:%d failed (%v)", host, port, err)
		return Unreachable
	}
	w.logf("RTSP source HEALTHY - TCP connection to %s:%d succeeded", host, port)
	return Healthy
}

func (w *Watchdog) cameraProbe() string {
	if w.cameraURL() == "" || w.CameraProbe == nil {
		return Unknown
	}
	return w.CameraProbe(w.ctx)
}

// waitForCamera waits up to maxWait for the camera to answer again.
func (w *Watchdog) waitForCamera(maxWait time.Duration) bool {
	if w.cameraURL() == "" || !w.Cfg.RTSPCheck {
		return true
	}
	w.logf("Waiting up to %.0fs for RTSP source to become available...", maxWait.Seconds())
	start := w.now()
	for n := 1; w.now().Sub(start) < maxWait; n++ {
		if w.cameraTCP() == Healthy {
			switch w.cameraProbe() {
			case Healthy, Unknown:
				w.logf("RTSP source recovered after %d checks (%.0fs)", n, w.now().Sub(start).Seconds())
				if w.st.rtspWasDown {
					w.alert("rtsp_recovered", fmt.Sprintf("Camera RTSP source is back online after %.0f seconds", w.now().Sub(start).Seconds()))
					w.st.rtspWasDown = false
				}
				return true
			}
		}
		w.logf("RTSP source still unreachable (check #%d, %.0fs elapsed)", n, w.now().Sub(start).Seconds())
		if !w.isleep(10 * time.Second) {
			w.logf("Operator stopped the broadcast - abandoning the RTSP wait")
			return false
		}
	}
	w.logf("RTSP source did not recover within %.0fs", maxWait.Seconds())
	return false
}

// ---- status -----------------------------------------------------------------

// status: live | offline | error, plus the snapshot when the API was used.
func (w *Watchdog) status() (string, *youtube.Snapshot) {
	if w.API != nil && w.API.Configured() {
		snap := w.API.Snapshot(w.ctx, -1)
		if !snap.Available {
			w.logf("YouTube API unavailable: %s", snap.Note)
			return "error", &snap
		}
		health := ""
		if snap.Ingest != nil {
			health = snap.Ingest.Health
		}
		if b := snap.Broadcast; b != nil && b.State == "active" {
			viewers := "None"
			if b.Viewers != nil {
				viewers = strconv.Itoa(*b.Viewers)
			}
			w.logf("Stream is LIVE ('%s', viewers: %s, ingest: %s)", b.Title, viewers, orNA(health))
			return "live", &snap
		}
		detail := "no active broadcast"
		if snap.Broadcast != nil {
			detail = "lifecycle=" + snap.Broadcast.Lifecycle
		}
		w.debugf("Stream status: OFFLINE (%s, ingest: %s)", detail, orNA(health))
		return "offline", &snap
	}
	return w.statusURL(), nil
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}

// statusURL polls the external PHP status endpoint (installs without API
// credentials).
func (w *Watchdog) statusURL() string {
	u := w.Cfg.StatusURL
	if u == "" {
		w.logf("WATCHDOG_STATUS_URL not configured")
		return "error"
	}
	w.debugf("Checking status URL: %s", u)
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		w.logf("Error checking stream status: %v", err)
		return "error"
	}
	req.Header.Set("User-Agent", "VantageCam-Watchdog/3.0")
	client := w.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		w.logf("URL error checking status: %v - URL: %s", err, u)
		return "error"
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		w.logf("HTTP error checking status: %d - URL: %s", resp.StatusCode, u)
		return "error"
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		w.logf("Invalid JSON from status endpoint: %v", err)
		return "error"
	}
	status, _ := data["status"].(string)
	w.debugf("Status API response: status=%s, viewers=%v, title=%v", status, data["viewers"], data["title"])
	switch status {
	case "live":
		w.logf("Stream is LIVE with %v viewers", data["viewers"])
		return "live"
	case "offline":
		w.debugf("Stream status: OFFLINE")
		return "offline"
	case "error":
		w.logf("Status API returned error: %v", data["message"])
	default:
		w.logf("Unknown status from API: %s", status)
	}
	return "error"
}

func ingestHealth(s *youtube.Snapshot) string {
	if s == nil || s.Ingest == nil {
		return ""
	}
	return s.Ingest.Health
}

// ---- recovery actions -------------------------------------------------------

func (w *Watchdog) backoff() time.Duration {
	base := float64(w.Cfg.InitialDelay) * math.Pow(2, float64(min(w.st.Attempt, 20)))
	r := rand.Float64
	if w.Rand != nil {
		r = w.Rand
	}
	d := base + (r()*2-1)*base*0.3
	return time.Duration(min(d, float64(w.Cfg.MaxDelay))).Truncate(time.Second)
}

// restartStream stops the encoder and holds the relaunch for the backoff.
// It reports whether a restart was actually made.
func (w *Watchdog) restartStream() bool {
	w.banner()
	w.logf("INITIATING STREAM RESTART")
	w.banner()
	// A skipped restart (camera down) is not an attempt
	if w.Cfg.RTSPCheck && w.cameraURL() != "" {
		w.logf("Checking RTSP source health before restart...")
		if w.cameraTCP() == Unreachable {
			w.logf("RTSP source is unreachable - waiting for it to come back...")
			if !w.st.rtspWasDown {
				w.alert("rtsp_down", "RTSP Source: "+redact.MaskRTSPURL(w.cameraURL())+"\nThe watchdog will wait for the camera to come back online.")
				w.st.rtspWasDown = true
			}
			if !w.waitForCamera(300 * time.Second) {
				w.logf("RTSP source still unreachable - will retry on next loop")
				return false
			}
		} else {
			w.logf("RTSP source is healthy, proceeding with restart")
		}
	}
	if w.paused() {
		w.logf("Broadcast is stopped by the operator - not restarting.")
		return false
	}
	// No encoder: the supervisor is already in its own retry loop, and a hold
	// would only freeze it.
	if !w.encoderRunning() {
		w.logf("FFmpeg is not running - the supervisor is already retrying startup. Skipping watchdog restart (no hold imposed).")
		return false
	}
	w.incrementAttempt()
	w.logf("Attempt #%d - Total restarts: %d", w.st.Attempt, w.st.TotalRestarts)
	delay := w.backoff()
	w.logf("Calculated backoff delay: %d seconds", int(delay.Seconds()))
	w.writeHold(w.now().Add(delay))
	w.logf("Stopping FFmpeg gracefully...")
	w.Encoder.StopEncoder()
	w.logf("Waiting %d seconds before allowing FFmpeg restart...", int(delay.Seconds()))
	if !w.isleep(delay) {
		w.logf("Operator stopped the broadcast during the backoff - restart abandoned")
		w.clearHold()
		return false
	}
	w.logf("FFmpeg should auto-restart via the supervisor")
	w.banner()
	return true
}

func ytMsg(err error) string { return youtube.AsError(err).Message }

// goLive transitions an upcoming broadcast fed by our stream to live - the
// API form of Studio's Go Live button.
func (w *Watchdog) goLive(b *youtube.Broadcast, in *youtube.Ingest) bool {
	id, lc, title := b.ID, b.Lifecycle, b.Title
	w.banner()
	w.logf("GO LIVE via API: '%s' (%s) is %s, stream %s", title, id, lc, in)
	w.banner()
	w.event("watchdog", fmt.Sprintf("Pressing Go Live through the API for '%s' (was %s)", title, lc), "warn")
	w.alert("go_live", fmt.Sprintf("'%s' lifecycle %s; ingest %s. Attempt #%d", title, lc, in.Health, w.st.GoLiveAttempts))
	w.st.LastGoLive = w.now()
	w.save()

	waitFor := func(statuses ...string) string {
		for waited := 0; waited < 60; waited += 10 {
			if !w.isleep(10 * time.Second) {
				return ""
			}
			nb, err := w.API.GetBroadcast(w.ctx, id)
			if err != nil || nb == nil {
				return ""
			}
			for _, s := range statuses {
				if nb.Lifecycle == s {
					return s
				}
			}
		}
		if nb, err := w.API.GetBroadcast(w.ctx, id); err == nil && nb != nil {
			return nb.Lifecycle
		}
		return ""
	}

	var newLC string
	var err error
	switch lc {
	case "ready", "created":
		// With a monitor stream the broadcast passes through testing first.
		// The flag is not always reported, so a refused direct transition
		// falls back to the two-step path.
		if b.MonitorStream != nil && *b.MonitorStream {
			w.logf("Monitor stream enabled - transitioning to testing first")
			if _, err = w.API.Transition(w.ctx, id, "testing"); err == nil {
				w.logf("Lifecycle after testing transition: %s", waitFor("testing", "live", "liveStarting"))
			}
		}
		if err == nil {
			newLC, err = w.API.Transition(w.ctx, id, "live")
			if err != nil {
				msg := ytMsg(err)
				if strings.Contains(msg, "invalidTransition") || strings.Contains(strings.ToLower(msg), "transition") {
					w.logf("Direct live transition refused (%s) - trying via testing", msg)
					if _, err = w.API.Transition(w.ctx, id, "testing"); err == nil {
						waitFor("testing", "live", "liveStarting")
						newLC, err = w.API.Transition(w.ctx, id, "live")
					}
				}
			}
		}
	case "testing", "testStarting":
		newLC, err = w.API.Transition(w.ctx, id, "live")
	default:
		w.logf("Lifecycle %s is not something Go Live applies to", lc)
		return false
	}
	w.API.Invalidate()
	if err != nil {
		w.logf("Go Live via API failed: %s", ytMsg(err))
		w.event("watchdog", "Go Live via the API failed: "+ytMsg(err), "error")
		return false
	}
	w.logf("Go Live accepted - lifecycle now %s", newLC)
	w.event("watchdog", fmt.Sprintf("Go Live accepted for '%s' (lifecycle %s)", title, newLC), "success")
	return true
}

// createBroadcast makes a broadcast (modelled on the channel's last one),
// binds our stream to it and returns it for goLive.
func (w *Watchdog) createBroadcast(in *youtube.Ingest) *youtube.Broadcast {
	title, desc, privacy := w.Cfg.BroadcastTitle, w.Cfg.BroadcastDesc, w.Cfg.HealthyVisibility
	var dvr *bool
	latency := ""
	var tmpl *youtube.Broadcast
	for _, status := range []string{"upcoming", "completed"} {
		items, err := w.API.ListBroadcasts(w.ctx, status, 3)
		if err != nil {
			w.logf("Could not read a template broadcast: %s", ytMsg(err))
			break
		}
		if len(items) > 0 {
			tmpl = &items[0]
			break
		}
	}
	if tmpl != nil {
		if title == "" {
			title = tmpl.Title
		}
		if desc == "" {
			desc = tmpl.Description
		}
		dvr, latency = tmpl.DVR, youtube.Str(tmpl.Latency)
		if youtube.ValidPrivacy(tmpl.Privacy) && !w.Cfg.AutoVisibility {
			privacy = tmpl.Privacy
		}
	}
	if title == "" {
		title = "Live stream"
	}
	w.banner()
	model := ""
	if tmpl != nil {
		model = fmt.Sprintf(", modelled on '%s'", tmpl.Title)
	}
	w.logf("CREATE BROADCAST: '%s' (%s), bound to stream %s%s", title, privacy, in.ID, model)
	w.banner()
	b, err := w.API.InsertBroadcast(w.ctx, youtube.NewBroadcast{Title: title, Description: desc, Privacy: privacy,
		AutoStart: true, AutoStop: true, DVR: dvr, Latency: latency})
	if err == nil {
		w.logf("Created broadcast %s (%s)", b.ID, b.Lifecycle)
		if in.ID != "" {
			if b, err = w.API.BindBroadcast(w.ctx, b.ID, in.ID); err == nil {
				w.logf("Bound stream %s - lifecycle %s", in.ID, b.Lifecycle)
			}
		}
	}
	w.st.CreatedEpisode++ // a refusal counts too - do not hammer insert
	if err != nil {
		w.save()
		w.logf("Creating/binding a broadcast failed: %s", ytMsg(err))
		w.event("watchdog", "Creating a broadcast through the API failed: "+ytMsg(err), "error")
		return nil
	}
	w.event("watchdog", fmt.Sprintf("Created broadcast '%s' through the API and bound the stream", title), "warn")
	w.alert("broadcast_created", fmt.Sprintf("'%s' (%s) - %s", title, privacy, b.WatchURL))
	w.st.Created++
	w.save()
	if tmpl != nil && tmpl.Thumbnail != nil {
		if err := w.API.CopyThumbnail(w.ctx, *tmpl.Thumbnail, b.ID); err != nil {
			w.logf("Thumbnail not copied (%s) - YouTube will use a frame", ytMsg(err))
		} else {
			w.logf("Copied the previous broadcast's thumbnail")
		}
	}
	w.API.Invalidate()
	return b
}

func (w *Watchdog) rebind(b *youtube.Broadcast, in *youtube.Ingest) *youtube.Broadcast {
	nb, err := w.API.BindBroadcast(w.ctx, b.ID, in.ID)
	if err != nil {
		w.logf("Rebinding the broadcast failed: %s", ytMsg(err))
		w.event("watchdog", "Binding our stream to the broadcast failed: "+ytMsg(err), "error")
		return nil
	}
	w.logf("Rebound '%s' from stream %s to ours (%s) - lifecycle %s", nb.Title, youtube.Str(b.BoundStreamID), in.ID, nb.Lifecycle)
	w.event("watchdog", fmt.Sprintf("Bound our stream to '%s' (was on another stream key)", nb.Title), "warn")
	w.API.Invalidate()
	return nb
}

// coldRestart stops the encoder, waits until YouTube reports the stream
// inactive, then releases the relaunch. A quick reconnect re-attaches to the
// broadcast that already ended; only inactive -> active makes YouTube
// auto-start a new one. This automates the operator's Stop, wait, Start.
func (w *Watchdog) coldRestart(reason string) bool {
	if w.paused() {
		return false
	}
	if !w.encoderRunning() {
		w.logf("Cold restart requested but no encoder is running - the supervisor is already relaunching")
		return false
	}
	margin := min(w.Cfg.ColdMaxMargin, w.Cfg.ColdMargin*time.Duration(1<<min(w.st.ColdRestarts, 6)))
	w.banner()
	w.logf("COLD RESTART: %s", reason)
	w.logf("Stopping the encoder and waiting up to %.0fs for YouTube to report the stream inactive, then %.0fs more (cold restart #%d this episode)",
		w.Cfg.ColdMaxGap.Seconds(), margin.Seconds(), w.st.ColdRestarts+1)
	w.banner()
	w.event("watchdog", "Cold restart: "+reason, "warn")
	w.alert("cold_restart", reason)
	w.st.TotalRestarts++
	w.st.LastRestart = w.now()
	w.st.ColdRestarts++
	w.st.LastColdRestart = w.now()
	w.save()

	// Hold the supervisor until released below (or until the cap expires)
	w.writeHold(w.now().Add(w.Cfg.ColdMaxGap + margin + 30*time.Second))
	w.Encoder.StopEncoder()

	started := w.now()
	released := false
	for w.now().Sub(started) < w.Cfg.ColdMaxGap {
		if !w.isleep(15 * time.Second) {
			w.logf("Operator stopped the broadcast during the cold restart - abandoned")
			w.clearHold()
			return false
		}
		snap := w.API.Snapshot(w.ctx, 0)
		waited := int(w.now().Sub(started).Seconds())
		if !snap.Available {
			w.logf("Cold restart: YouTube API unavailable (%s) after %ds", snap.Note, waited)
			continue
		}
		in := snap.Ingest
		if in == nil || in.StreamStatus != "active" || ((in.Health == "" || in.Health == "noData") && waited >= 60) {
			st, h := "gone", "n/a"
			if in != nil {
				st, h = orDefault(in.StreamStatus, "gone"), orNA(in.Health)
			}
			w.logf("Cold restart: YouTube reports the stream %s/%s after %ds", st, h, waited)
			released = true
			break
		}
		w.logf("Cold restart: YouTube still reports the stream %s/%s after %ds - waiting", in.StreamStatus, in.Health, waited)
	}
	if !released {
		w.logf("Cold restart: YouTube never reported the stream inactive within %.0fs - relaunching anyway", w.Cfg.ColdMaxGap.Seconds())
	}
	w.logf("Cold restart: holding the encoder down %.0fs more so YouTube fully releases the stream", margin.Seconds())
	if !w.isleep(margin) {
		return false
	}
	w.clearHold()
	w.logf("Cold restart: hold released - the supervisor relaunches the encoder now")
	return true
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// verify outcomes
const (
	verifyFailed = iota
	verifyOK
	verifyGoLive // the broadcast sits at "ready": hand it to Go Live
)

// verify waits for the stream to come back and stay live.
func (w *Watchdog) verify() int {
	w.logf("Waiting 20 seconds for stream to stabilize...")
	if !w.isleep(20 * time.Second) {
		return verifyFailed
	}
	w.logf("Verifying stream status for up to %.0f seconds...", w.Cfg.VerificationWindow.Seconds())
	poll := w.Cfg.VerificationPoll
	needed := max(1, int(math.Ceil(w.Cfg.StabilityThreshold.Seconds()/poll.Seconds())))
	stable := 0
	started := w.now()
	for w.now().Sub(started) < w.Cfg.VerificationWindow {
		status, snap := w.status()
		w.st.LastStatus, w.st.IngestHealth, w.st.LastCheck = status, ingestHealth(snap), w.now()
		w.save()
		if status == "live" {
			stable++
			w.logf("Stream LIVE (stable count: %d/%d)", stable, needed)
			if stable >= needed {
				w.logf("[OK] Stream verified stable!")
				return verifyOK
			}
		} else {
			stable = 0
			w.logf("Stream status: %s (%ds into verification, ingest: %s)", status, int(w.now().Sub(started).Seconds()), orNA(w.st.IngestHealth))
			// YouTube parked the broadcast at "ready": after a minute it is
			// not going to start by itself - hand it to Go Live now.
			if snap != nil && w.Cfg.GoLive && !w.paused() {
				verdict, why := youtube.Assess(snap.Broadcast, snap.Ingest)
				if verdict == youtube.VerdictGoLive || verdict == youtube.VerdictRebind {
					if w.st.ReadySince.IsZero() {
						w.st.ReadySince = w.now()
					}
					if w.now().Sub(w.st.ReadySince) >= w.Cfg.GoLiveReady {
						w.logf("Broadcast is ready but YouTube is not starting it (%s) - leaving verification early for Go Live", why)
						return verifyGoLive
					}
				} else {
					w.st.ReadySince = time.Time{}
				}
			}
		}
		if !w.isleep(poll) {
			w.logf("Operator stopped the broadcast - verification abandoned")
			return verifyFailed
		}
	}
	w.logf("Stream did not recover within verification window")
	return verifyFailed
}

// ensurePublic sets the live broadcast public when it is not.
func (w *Watchdog) ensurePublic() bool {
	if w.API == nil || !w.API.Configured() {
		return false
	}
	b, err := w.API.ActiveBroadcast(w.ctx)
	if err != nil {
		w.credentialError("Failed to get active broadcast", err)
		return false
	}
	if b == nil || b.State != "active" {
		w.logf("No active broadcast found")
		return false
	}
	w.logf("Active broadcast: '%s' - Privacy: %s", b.Title, b.Privacy)
	if b.Privacy == "public" {
		w.logf("Broadcast is already PUBLIC")
		return true
	}
	w.logf("Broadcast is %s, changing to PUBLIC...", strings.ToUpper(b.Privacy))
	p, err := w.API.SetPrivacy(w.ctx, b.ID, "public")
	if err != nil {
		w.credentialError("Failed to set broadcast public", err)
		return false
	}
	w.logf("Broadcast visibility updated to: %s", p)
	w.API.Invalidate()
	if p == "public" {
		w.discord("[OK] Broadcast Set to PUBLIC",
			fmt.Sprintf("**%s**\n\nVisibility changed from `%s` to `public`.", b.Title, b.Privacy), notify.Green, false)
	}
	return p == "public"
}

// credentialError logs an API failure and raises the matching alert.
func (w *Watchdog) credentialError(what string, err error) {
	ye := youtube.AsError(err)
	w.logf("%s: %s", what, ye.Message)
	switch ye.Kind {
	case "token_expired", "invalid_credentials", "insufficient_scope", "api_error":
		w.alert(ye.Kind, ye.Message)
	}
}

func (w *Watchdog) validateCredentials() bool {
	if w.API == nil || !w.API.Configured() {
		w.logf("YouTube API: Not configured (auto-PUBLIC disabled)")
		return true
	}
	w.logf("YouTube API: Validating credentials...")
	if _, err := w.API.AccessToken(w.ctx); err != nil {
		w.credentialError("YouTube API", err)
		w.logf("YouTube API: CREDENTIAL VALIDATION FAILED!")
		w.logf("YouTube API: The watchdog will continue but cannot set streams to PUBLIC.")
		return false
	}
	w.logf("YouTube API: Credentials validated successfully!")
	return true
}

func onOff(b bool) string {
	if b {
		return "Enabled"
	}
	return "Disabled"
}

func (w *Watchdog) validateDiscord() {
	if w.Discord == nil || !w.Discord.Configured() {
		w.logf("Discord Alerts: Not configured")
		return
	}
	w.logf("Discord Alerts: Testing webhook...")
	c := w.Cfg
	ok := w.discord("VantageCam Watchdog Started",
		"The self-healing watchdog is now monitoring your stream.\n\n**Configuration:**\n"+
			fmt.Sprintf("- Startup delay: %.0fs\n- Check interval: %.0fs\n- Verification timeout: %.0fs\n- RTSP health check: %s\n- Verbose logging: %s",
				c.StartupDelay.Seconds(), c.CheckInterval.Seconds(), c.VerificationWindow.Seconds(), onOff(c.RTSPCheck), onOff(c.Verbose)),
		notify.Green, false)
	if ok {
		w.logf("Discord Alerts: Webhook validated successfully!")
	} else {
		w.logf("Discord Alerts: Could not send test message - check webhook URL")
	}
}
