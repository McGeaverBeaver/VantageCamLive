package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
	"github.com/McGeaverBeaver/VantageCamLive/internal/vertical"
)

func round(x float64, n int) float64 {
	p := math.Pow(10, float64(n))
	return math.RoundToEven(x*p) / p
}

func readText(path, def string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	return strings.TrimSpace(string(data))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readJSONFile(path string) (any, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	return v, true
}

// ---------------------------------------------------------------- CPU

type cpuSampler struct {
	mu        sync.Mutex
	prevTotal uint64
	prevIdle  uint64
	have      bool
	prevProcs map[int]uint64
}

// sample returns per-pid CPU% and the system's under -1.
func (c *cpuSampler) sample(pids []int) map[int]float64 {
	out := map[int]float64{}
	c.mu.Lock()
	defer c.mu.Unlock()
	total, idle, ok := cpuTotals()
	if !ok {
		return out
	}
	ncpu := float64(runtime.NumCPU())
	if c.have && total > c.prevTotal {
		dt := float64(total - c.prevTotal)
		dIdle := float64(idle - c.prevIdle)
		out[-1] = round(math.Max(0, (dt-dIdle)/dt*100), 1)
		for _, pid := range pids {
			pj, ok := procJiffies(pid)
			if !ok {
				delete(c.prevProcs, pid)
				continue
			}
			if prev, seen := c.prevProcs[pid]; seen && pj >= prev {
				out[pid] = round(float64(pj-prev)/dt*100*ncpu, 1)
			}
			c.prevProcs[pid] = pj
		}
	} else {
		for _, pid := range pids {
			if pj, ok := procJiffies(pid); ok {
				c.prevProcs[pid] = pj
			}
		}
	}
	c.prevTotal, c.prevIdle, c.have = total, idle, true
	return out
}

func cpuOf(m map[int]float64, pid int) any {
	if pid == 0 {
		return nil
	}
	if v, ok := m[pid]; ok {
		return v
	}
	return nil
}

// ---------------------------------------------------------------- camera probe

type rtspProbe struct {
	source func() string
	ttl    time.Duration
	mu     sync.Mutex
	last   time.Time
	state  string
}

// parseRTSP splits on the LAST "@" so an "@" in the password cannot shift
// the host.
func parseRTSP(u string) (string, int) {
	if u == "" {
		return "", 0
	}
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.LastIndex(u, "@"); i >= 0 {
		u = u[i+1:]
	}
	hp, _, _ := strings.Cut(u, "/")
	if strings.HasPrefix(hp, "[") {
		host, rest, _ := strings.Cut(hp[1:], "]")
		port := 554
		if strings.HasPrefix(rest, ":") && isDigits(rest[1:]) {
			port, _ = strconv.Atoi(rest[1:])
		}
		return host, port
	}
	if i := strings.LastIndex(hp, ":"); i >= 0 {
		port := 554
		if isDigits(hp[i+1:]) {
			port, _ = strconv.Atoi(hp[i+1:])
		}
		return hp[:i], port
	}
	return hp, 554
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (p *rtspProbe) check() string {
	host, port := parseRTSP(p.source())
	if host == "" {
		return "unknown"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.last.IsZero() && time.Since(p.last) < p.ttl {
		return p.state
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 1500*time.Millisecond)
	if err == nil {
		c.Close()
		p.state = "reachable"
	} else {
		p.state = "unreachable"
	}
	p.last = time.Now()
	return p.state
}

// ---------------------------------------------------------------- progress

// ParseProgress reads the newest key=value block of FFmpeg's -progress file.
func ParseProgress(path string, now time.Time) map[string]any {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	size := fi.Size()
	if size > 4096 {
		_, _ = f.Seek(size-4096, 0)
	}
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	stats := map[string]string{}
	for _, line := range strings.Split(strings.ToValidUTF8(string(buf[:n]), "�"), "\n") {
		line = strings.TrimRight(line, "\r")
		if k, v, ok := strings.Cut(line, "="); ok {
			stats[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	out := map[string]any{"age_seconds": round(now.Sub(fi.ModTime()).Seconds(), 1), "file_bytes": size}
	for _, k := range []string{"frame", "fps", "bitrate", "speed"} {
		if v, ok := stats[k]; ok {
			out[k] = v
		}
	}
	if v, ok := stats["out_time"]; ok {
		out["out_time"] = v
	} else if v, ok := stats["out_time_ms"]; ok {
		if us, err := strconv.ParseInt(v, 10, 64); err == nil {
			out["out_time"] = time.Unix(0, 0).UTC().Add(time.Duration(us) * time.Microsecond).Format("15:04:05")
		}
	}
	return out
}

// ---------------------------------------------------------------- metrics

// Metrics samples encoder telemetry every 5 s, ~15 minutes of history.
type Metrics struct {
	s       *Server
	mu      sync.Mutex
	samples []map[string]any
}

const (
	metricsInterval = 5 * time.Second
	metricsPoints   = 180
)

var kbpsRE = regexp.MustCompile(`^\s*([0-9.]+)\s*([kM]?)bits/s`)

func kbps(v any) any {
	s, _ := v.(string)
	m := kbpsRE.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return nil
	}
	if m[2] == "M" {
		return f * 1000
	}
	return f
}

func numX(v any) any {
	s, _ := v.(string)
	f, err := strconv.ParseFloat(strings.TrimRight(s, "x"), 64)
	if err != nil {
		return nil
	}
	return f
}

func (m *Metrics) sampleOnce() {
	s := m.s
	prog := ParseProgress(s.p("ffmpeg_progress.txt"), s.now())
	running := s.Engine != nil && s.Engine.EncoderPID() != 0
	point := map[string]any{"t": s.now().Unix(), "bitrate": nil, "fps": nil, "speed": nil}
	if prog != nil && running {
		point["bitrate"], point["fps"], point["speed"] = kbps(prog["bitrate"]), numX(prog["fps"]), numX(prog["speed"])
	}
	m.mu.Lock()
	m.samples = append(m.samples, point)
	if len(m.samples) > metricsPoints {
		m.samples = append([]map[string]any(nil), m.samples[len(m.samples)-metricsPoints:]...)
	}
	m.mu.Unlock()
}

func (m *Metrics) history() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any{}, m.samples...)
}

// Run samples until ctx ends.
func (m *Metrics) Run(ctx context.Context) {
	t := time.NewTicker(metricsInterval)
	defer t.Stop()
	for {
		func() {
			defer func() { _ = recover() }()
			m.sampleOnce()
		}()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---------------------------------------------------------------- status

func (s *Server) countMusic() int {
	entries, err := os.ReadDir(s.p("music"))
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".mp3") {
			n++
		}
	}
	return n
}

func (s *Server) buildStatus(ctx context.Context) obj {
	now := s.now()
	encoderDefault := "software"
	if s.Cfg.HardwareAccel {
		encoderDefault = "vaapi"
	}
	audio := readText(s.p("audio_mode"), "muted")
	pid := 0
	var started time.Time
	paused := false
	if s.Engine != nil {
		pid = s.Engine.EncoderPID()
		_, started, _ = s.Engine.Encoder()
		paused = s.Engine.Paused()
	} else {
		paused = exists(s.p("stream_paused"))
	}
	pst := s.preview.Status()
	pids := []int{}
	if pid != 0 {
		pids = append(pids, pid)
	}
	if pp, _ := pst["pid"].(int); pp != 0 {
		pids = append(pids, pp)
	}
	cpu := s.cpu.sample(pids)
	memTotal, memAvail := memInfo()

	var wd any
	if v, ok := readJSONFile(s.p("watchdog_state.json")); ok {
		wd = v
	}
	hold := 0
	if n, err := strconv.ParseInt(readText(s.p("restart_hold"), "0"), 10, 64); err == nil {
		hold = int(max(0, n-now.Unix()))
	}
	sup := obj{}
	if v, ok := readJSONFile(s.p("supervisor_state.json")); ok {
		if m, ok := v.(map[string]any); ok {
			sup = m
		}
	}
	if pid == 0 {
		if ph, _ := sup["phase"].(string); ph == "running" || ph == "fallback" {
			sup["phase"] = "starting"
		}
	}
	next := int64(0)
	switch x := sup["next_retry_at"].(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			next = int64(f)
		}
	}
	sup["next_retry_in"] = max(0, next-now.Unix())
	uptime := 0
	if pid != 0 && !started.IsZero() {
		uptime = int(now.Sub(started).Seconds())
	}
	var pidOut any
	if pid != 0 {
		pidOut = pid
	}
	var progress any
	if p := ParseProgress(s.p("ffmpeg_progress.txt"), now); p != nil {
		progress = p
	}
	ytKey := s.secret("youtube_key") != ""
	pv := merge(obj{}, pst, obj{"cpu_percent": cpuOf(cpu, intOf(pst["pid"]))})
	var sys any
	if v, ok := cpu[-1]; ok {
		sys = v
	}
	return obj{
		"time": now.Unix(),
		"stream": obj{
			"mode":                 readText(s.p("stream_mode"), "unknown"),
			"restart_hold_seconds": hold,
			"supervisor":           sup,
			"paused":               paused,
			"broadcasting":         pid != 0,
			"pid":                  pidOut,
			"uptime_seconds":       uptime,
			"direct_youtube_mode":  ytKey && !s.Cfg.LocalStream,
			"youtube_configured":   ytKey,
			"local_stream_enabled": s.Cfg.LocalStream,
			"fallback_enabled":     s.Cfg.FallbackEnabled,
			"encoder":              readText(s.p("encoder_mode"), encoderDefault),
			"resolution":           s.Cfg.Width + "x" + s.Cfg.Height,
			"cpu_percent":          cpuOf(cpu, pid),
			"progress":             progress,
		},
		"camera": obj{
			"rtsp_configured":       s.secret("rtsp_source") != "",
			"rtsp_status":           s.rtsp.check(),
			"snapshot_error":        s.snap.lastError(),
			"snapshot_from_preview": exists(s.preview.camJPG()),
		},
		"audio": obj{
			"mode":        audio,
			"muted":       audio == "muted",
			"music":       audio == "music",
			"music_files": s.countMusic(),
		},
		"youtube":   s.youtubeInfo(ctx, false),
		"watchdog":  obj{"enabled": s.Cfg.WatchdogEnabled, "state": wd},
		"day_night": s.dayNightInfo(ctx),
		"program":   s.programSummary(),
		"preview":   pv,
		"system": obj{
			"load":                loadAvg(),
			"cpu_percent":         sys,
			"mem_total_bytes":     memTotal,
			"mem_available_bytes": memAvail,
			"cpu_count":           runtime.NumCPU(),
		},
	}
}

func intOf(v any) int {
	n, _ := v.(int)
	return n
}

func (s *Server) dayNightInfo(ctx context.Context) any {
	c := &s.dayNight
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data != nil && time.Since(c.at) < time.Minute {
		return c.data
	}
	info := obj{"configured_mode": s.Cfg.DayNightMode}
	switch {
	case s.Sun == nil:
		info["mode"], info["source"], info["error"] = nil, "unavailable", "day/night switch not running"
	case s.Cfg.DayNightMode == "sun":
		mode, source := s.Sun.Resolve(ctx)
		t := s.Sun.Cached()
		info["mode"], info["source"] = mode, source
		info["sunrise"], info["sunset"] = nilIfEmpty(t.Sunrise), nilIfEmpty(t.Sunset)
		info["offset_minutes"] = s.Sun.Cfg.OffsetMinutes
	default:
		info["mode"], info["source"] = s.Sun.ClockMode(s.now()), "clock"
		info["day_start_hour"], info["day_end_hour"] = s.Sun.Cfg.DayStartHour, s.Sun.Cfg.DayEndHour
	}
	c.at, c.data = time.Now(), info
	return info
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Server) programSummary() obj {
	if s.Scenes == nil {
		return obj{"program": nil, "on_air": "unknown", "error": "scenes unavailable"}
	}
	v := s.Scenes.View()
	return obj{"program": v.Program, "program_name": v.ProgramName, "on_air": v.OnAir,
		"preview": v.Preview, "preview_name": v.PreviewName}
}

func (s *Server) scenePayload() obj {
	v := s.Scenes.View()
	st := toPlain(v).(map[string]any)
	st["backgrounds"] = s.Scenes.Backgrounds()
	return obj{"scenes_state": st}
}

func (s *Server) youtubeInfo(ctx context.Context, force bool) obj {
	if s.YouTube == nil || s.YouTube.Client == nil || !s.YouTube.Client.Configured() {
		return obj{"configured": false,
			"note": "Set YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET and YOUTUBE_REFRESH_TOKEN to control the broadcast from here."}
	}
	s.ytMu.Lock()
	age := time.Duration(-1)
	if force {
		age = 0
	}
	snap := s.YouTube.Snapshot(ctx, age)
	s.ytMu.Unlock()
	var ingest any
	if snap.Ingest != nil {
		ingest = snap.Ingest
	}
	var b any
	if snap.Broadcast != nil {
		b = snap.Broadcast
	}
	data := obj{"configured": true, "available": snap.Available, "broadcast": b, "note": snap.Note,
		"ingest": ingest, "ingest_note": snap.IngestNote, "polled_at": int64(snap.At)}
	if snap.Vertical != nil {
		data["vertical"] = snap.Vertical
	}
	if !snap.Available {
		kind := snap.Kind
		if kind == "" {
			kind = "api_error"
		}
		data["kind"] = kind
	}
	return data
}

var keyCharsRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// inspectStreamKey sanity-checks the stream key without ever revealing it.
func (s *Server) inspectStreamKey() obj {
	key := s.secret("youtube_key")
	if key == "" {
		return obj{"configured": false, "ok": nil, "note": "no YouTube stream key is set"}
	}
	stripped := strings.TrimSpace(key)
	problems := []string{}
	if key != stripped {
		problems = append(problems, "has leading/trailing whitespace (likely a stray newline or space from an edit)")
	}
	if strings.IndexFunc(key, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		problems = append(problems, "contains control characters (e.g. a Windows carriage return)")
	}
	if strings.Contains(stripped, " ") {
		problems = append(problems, "contains an internal space")
	}
	chk := stripped
	if chk == "" {
		chk = "x"
	}
	if !keyCharsRE.MatchString(chk) {
		problems = append(problems, "contains characters outside the usual letters/digits/dashes")
	}
	if n := len([]rune(stripped)); n < 16 || n > 64 {
		problems = append(problems, fmt.Sprintf("is %d characters long (YouTube keys are typically 20-24)", n))
	}
	note := "looks well-formed"
	if len(problems) > 0 {
		note = strings.Join(problems, "; ")
	}
	return obj{"configured": true, "ok": len(problems) == 0, "length": len([]rune(key)),
		"problems": problems, "note": note}
}

func (s *Server) verticalView() obj {
	v := s.Vertical.View()
	v["direct_mode"] = s.BootHadYouTubeKey && !s.Cfg.LocalStream
	return v
}

func (s *Server) configView() obj {
	mask := func(v string) string {
		if v != "" {
			return "•••• (set)"
		}
		return "(not set)"
	}
	masked := func(name string) string {
		if m := secrets.Masked(name, s.secret(name)); m != "" {
			return m
		}
		return "(not set)"
	}
	cam := "(not set)"
	if s.secret("rtsp_source") != "" && s.Relays != nil {
		cam = s.Relays.CameraInputURL()
	}
	e := s.Cfg.env
	return obj{
		"rtsp_source":            masked("rtsp_source"),
		"camera_input":           cam,
		"scaling_mode":           s.Cfg.ScalingMode,
		"hardware_accel":         s.Cfg.HardwareAccel,
		"encoder_active":         readText(s.p("encoder_mode"), "unknown"),
		"resolution":             s.Cfg.Width + "x" + s.Cfg.Height,
		"youtube_url":            s.Cfg.YouTubeURL,
		"youtube_key":            masked("youtube_key"),
		"simulcast_urls":         masked("simulcast_urls"),
		"youtube_bitrate":        e("YOUTUBE_BITRATE", "4500k"),
		"direct_youtube_mode":    s.secret("youtube_key") != "" && !s.Cfg.LocalStream,
		"enable_local_stream":    s.Cfg.LocalStream,
		"fallback_enabled":       s.Cfg.FallbackEnabled,
		"weather_enabled":        s.Cfg.WeatherEnabled,
		"weather_location":       e("WEATHER_LOCATION", ""),
		"weather_lat":            e("WEATHER_LAT", ""),
		"weather_lon":            e("WEATHER_LON", ""),
		"weather_timezone":       e("WEATHER_TIMEZONE", ""),
		"camera_heading":         e("CAMERA_HEADING", ""),
		"alerts_update_interval": e("ALERTS_UPDATE_INTERVAL", "900"),
		"watchdog_enabled":       s.Cfg.WatchdogEnabled,
		"watchdog_status_url":    e("WATCHDOG_STATUS_URL", "(not set)"),
		"discord_webhook":        mask(s.secret("discord_webhook_url")),
		"youtube_api":            mask(s.secret("youtube_refresh_token")),
		"audio_api_key":          mask(s.secret("audio_api_key")),
		"preview": obj{
			"fps":                  s.Cfg.PreviewFPS,
			"width":                s.Cfg.PreviewWidth,
			"idle_timeout_seconds": int(s.Cfg.PreviewIdle.Seconds()),
			"low_cpu_mode":         s.Cfg.PreviewLowCPU,
		},
		"day_start_hour": e("DAY_START_HOUR", "6"),
		"day_end_hour":   e("DAY_END_HOUR", "20"),
	}
}

// ---------------------------------------------------------------- secrets

func (s *Server) secretsView() obj {
	return obj{"store": s.Secrets.File, "secrets": s.Secrets.Describe()}
}

func (s *Server) replaceSecret(name string, value any) (bool, string, int) {
	var status *secrets.Status
	for _, d := range s.Secrets.Describe() {
		if d.Name == name {
			d := d
			status = &d
		}
	}
	if status == nil {
		return false, "unknown secret", 404
	}
	val, ok := value.(string)
	if !ok {
		return false, "value must be a string", 400
	}
	hadValue := s.secret(name) != ""
	if !status.Editable {
		return false, "this secret comes from a Docker secret file and cannot be changed here - replace the file instead", 409
	}
	if err := s.Secrets.Set(name, val); err != nil {
		if msg := secrets.Validate(name, val); msg != "" {
			return false, "not saved: the value " + msg, 400
		}
		return false, fmt.Sprintf("could not write the secrets store (%v)", err), 500
	}
	verb := "replaced"
	if val == "" {
		verb = "cleared"
	}
	s.log(fmt.Sprintf("Secret '%s' %s from the WebUI", name, verb))
	s.record("secret", fmt.Sprintf("Secret '%s' %s from the WebUI", name, verb), "info")
	if s.Relays != nil {
		if _, err := s.Relays.Render(); err != nil {
			s.log(fmt.Sprintf("Relay config refresh failed (%v)", err))
		}
	}
	running := s.Engine != nil && (s.Engine.EncoderPID() != 0 || s.Engine.CompositorPID() != 0)
	if name == vertical.KeySecret {
		vs := s.Vertical.Load()
		if !vs.Enabled {
			return true, "Saved. Turn the vertical stream on to use it.", 200
		}
		if hadValue && val != "" {
			s.Vertical.RequestReconnect()
			return true, "Saved - the vertical stream reconnects with it (16:9 not interrupted).", 200
		}
		if running {
			what := "added"
			act := "add"
			if val == "" {
				what, act = "cleared", "remove"
			}
			if ok, _ := s.Engine.Restart("vertical stream key " + what); ok {
				return true, "Saved - the encoder is restarting to " + act + " the 9:16 output.", 200
			}
			return true, "Saved - applies on the next encoder start.", 200
		}
		return true, "Saved - applies on the next encoder start.", 200
	}
	if name == "youtube_key" && val != "" && !s.BootHadYouTubeKey {
		return true, "Saved. Restart the container to start the YouTube leg.", 200
	}
	switch status.Applies {
	case "encoder":
		if running {
			if ok, _ := s.Engine.Restart(fmt.Sprintf("secret '%s' replaced", name)); ok {
				return true, "Saved - the encoder is restarting with it.", 200
			}
			return true, "Saved - applies on the next encoder start.", 200
		}
		return true, "Saved - applies on the next encoder start.", 200
	case "immediate":
		if name == "admin_pass" {
			return true, "Saved - in effect now (your browser will ask you to log in again).", 200
		}
		return true, "Saved - in effect now.", 200
	}
	return true, "Saved - restart the container to apply it.", 200
}

// ---------------------------------------------------------------- Home Assistant

func (s *Server) haPayload() obj {
	status := any(obj{})
	if v, ok := readJSONFile(s.p("ha_status.json")); ok {
		status = v
	}
	entities := map[string]any{}
	if v, ok := readJSONFile(s.p("ha_state.json")); ok {
		if m, ok := v.(map[string]any); ok {
			if e, ok := m["entities"].(map[string]any); ok {
				entities = e
			}
		}
	}
	pick := func(domains ...string) []obj {
		out := []obj{}
		for eid, raw := range entities {
			dom, _, _ := strings.Cut(eid, ".")
			found := false
			for _, d := range domains {
				found = found || d == dom
			}
			if !found {
				continue
			}
			v, _ := raw.(map[string]any)
			name := str(v["name"])
			if !truthy(v["name"]) {
				name = eid
			}
			out = append(out, obj{"id": eid, "name": name, "state": v["state"]})
		}
		sort.SliceStable(out, func(i, j int) bool {
			return strings.ToLower(out[i]["name"].(string)) < strings.ToLower(out[j]["name"].(string))
		})
		return out
	}
	names := obj{}
	if s.Scenes != nil {
		for id, sc := range s.Scenes.Load().Scenes {
			names[id] = sc.Name
		}
	}
	var pres any = obj{}
	if s.Presence != nil {
		pres = s.Presence.Status()
	}
	return obj{
		"configured":     s.HA.Configured(),
		"url":            s.HA.URL,
		"events_enabled": s.HA.Events,
		"event_prefix":   s.HA.EventPrefix,
		"status":         status,
		"people":         pick("person", "device_tracker"),
		"gates":          pick("input_boolean", "binary_sensor", "calendar", "schedule", "switch", "input_select"),
		"presence":       pres,
		"scene_names":    names,
	}
}

// ---------------------------------------------------------------- logs

func (s *Server) logFiles() map[string]string {
	return map[string]string{
		"watchdog": s.p("watchdog.log"),
		"ffmpeg":   s.p("ffmpeg.log"),
		"weather":  s.p("weather_debug.log"),
	}
}

func tailLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const window = 256 * 1024
	if fi.Size() > window {
		_, _ = f.Seek(fi.Size()-window, 0)
	}
	buf := make([]byte, window)
	m, _ := f.Read(buf)
	text := strings.ToValidUTF8(string(buf[:m]), "�")
	lines := splitLines(text)
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		lines[i] = redact.Redact(l)
	}
	return lines, nil
}

// splitLines matches Python's str.splitlines for \n, \r\n and \r.
func splitLines(t string) []string {
	t = strings.ReplaceAll(t, "\r\n", "\n")
	t = strings.ReplaceAll(t, "\r", "\n")
	if t == "" {
		return []string{}
	}
	t = strings.TrimSuffix(t, "\n")
	return strings.Split(t, "\n")
}

func (s *Server) layoutView() obj {
	return obj{
		"canvas":          obj{"width": layout.CanvasW, "height": layout.CanvasH},
		"overlays":        s.Layout.Load(),
		"labels":          layout.Labels,
		"weather_enabled": s.Cfg.WeatherEnabled,
	}
}
