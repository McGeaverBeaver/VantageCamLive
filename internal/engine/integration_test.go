package engine_test

// End-to-end test with real FFmpeg and MediaMTX: a test camera behind a
// password, a fake YouTube ingest, the Go engine in between. It checks the
// broadcast reaches the ingest, falls back to the BRB card when the camera
// goes away, comes back when it returns, and never shows a secret in a
// process's command line or the logs.
//
//	VCL_MEDIAMTX=/path/to/mediamtx go test ./internal/engine -run Integration -v
//
// Skipped when VCL_MEDIAMTX is not set or ffmpeg is not on the PATH.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/relays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/rtmprelay"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
)

const fakeWorld = `logLevel: warn
rtsp: yes
rtspAddress: :18555
rtspTransports: [tcp]
rtmp: yes
rtmpAddress: :11936
hls: no
webrtc: no
srt: no
moq: no
api: no
authMethod: internal
authInternalUsers:
  - user: cam
    pass: campass99
    ips: []
    permissions: [{action: read}]
  - user: any
    pass: ""
    ips: ['127.0.0.1', '::1']
    permissions: [{action: publish}, {action: read, path: live2/itestkey-123456}]
paths:
  all_others: {}
`

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) add(l string) { s.mu.Lock(); s.b.WriteString(l + "\n"); s.mu.Unlock() }
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var dump = func() string { return "" }

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s\n%s", what, dump())
}

func TestIntegration(t *testing.T) {
	mtx := os.Getenv("VCL_MEDIAMTX")
	if mtx == "" {
		t.Skip("VCL_MEDIAMTX not set")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found")
	}
	dir := t.TempDir()
	world := filepath.Join(dir, "world.yml")
	_ = os.WriteFile(world, []byte(fakeWorld), 0o644)
	wcmd := exec.Command(mtx, world)
	if err := wcmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer wcmd.Process.Kill()
	time.Sleep(time.Second)
	camera := func() *exec.Cmd {
		c := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=15",
			"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-g", "30", "-f", "rtsp", "-rtsp_transport", "tcp",
			"rtsp://127.0.0.1:18555/camsrc")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cam := camera()
	defer func() { _ = cam.Process.Kill() }()

	cfgDir := filepath.Join(dir, "config")
	_ = os.MkdirAll(cfgDir, 0o755)
	store := &secrets.Store{File: filepath.Join(cfgDir, "secrets.json"), Getenv: func(string) string { return "" }}
	_ = store.Set("rtsp_source", "rtsp://cam:campass99@127.0.0.1:18555/camsrc")
	_ = store.Set("youtube_key", "itestkey-123456")
	_ = store.Set("admin_pass", "integration-pass")
	store.RegisterRedaction()

	logs := &syncBuf{}
	files := engine.Files{Dir: cfgDir}
	dump = func() string {
		ff, _ := os.ReadFile(files.FFmpegLog())
		return logs.String() + "\n--- ffmpeg.log ---\n" + string(ff)
	}
	cfg := engine.Config{HardwareAccel: false, HWDecode: "auto", GPUOverlays: "auto", YouTubeURL: "rtmp://127.0.0.1:11936/live2",
		YouTubeBitrateK: 1500, YouTubeWidth: 1280, YouTubeHeight: 720, ScalingMode: "fill", SoftwarePreset: "ultrafast",
		SoftwareCRF: 30, FallbackEnabled: true, ReconnectSettle: 1, KeyframeSeconds: 2, WeatherEnabled: true,
		FFmpeg: "ffmpeg", FFprobe: "ffprobe", MediaMTX: mtx}
	rel := &relays.Relays{Store: store, Opt: relays.Options{CameraRelay: "auto", AdminUser: "cam_admin", TLSVerify: true,
		RelayPortBase: 19450, RuntimeDir: filepath.Join(dir, "run"), YouTubeURL: cfg.YouTubeURL}}
	e := &engine.Engine{Cfg: cfg, Files: files, Relays: rel, Relay: rtmprelay.New(logs.add),
		Events: &events.Log{File: filepath.Join(cfgDir, "events.jsonl")},
		Layout: &layout.Store{JSONPath: filepath.Join(cfgDir, "overlay_layout.json"), ShPath: filepath.Join(cfgDir, "overlay_layout.sh")},
		Runner: &engine.ExecRunner{Binary: "ffmpeg", ProgressFile: files.Progress(), LogFile: files.FFmpegLog(), Logf: logs.add},
		Logf:   logs.add}
	e.Health = &engine.NetHealth{
		CameraAddr: func() (string, int) { f := e.Facts(); return f.RTSPHost, f.RTSPPort },
		RelayOn:    func() bool { return e.Facts().CameraRelay }, RelayURL: "rtsp://127.0.0.1:8554/cam",
		IngestHost: "127.0.0.1", IngestPort: 11936, FFprobe: "ffprobe",
		CameraInput: func() string { return e.Facts().CameraInputURL },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	ingest := "rtsp://127.0.0.1:18555/live2/itestkey-123456"
	onAir := func() bool {
		out, err := exec.Command("ffprobe", "-v", "error", "-rtsp_transport", "tcp", "-show_entries", "stream=width", "-of", "csv=p=0", ingest).Output()
		return err == nil && strings.Contains(string(out), "1280")
	}
	mode := func() string { b, _ := os.ReadFile(files.StreamMode()); return strings.TrimSpace(string(b)) }
	waitFor(t, "camera on air", 45*time.Second, onAir)

	// Camera goes away: BRB card on air
	_ = cam.Process.Kill()
	_ = cam.Wait()
	waitFor(t, "fallback", 30*time.Second, func() bool { return mode() == "fallback" })
	waitFor(t, "BRB on air", 30*time.Second, onAir)

	// Camera returns: back to normal
	cam = camera()
	waitFor(t, "recovery", 45*time.Second, func() bool { return mode() == "normal" && strings.Contains(logs.String(), "Switching to Normal") })
	waitFor(t, "camera on air again", 30*time.Second, onAir)

	// The watchdog's managed restart: hold 4 s, stop, relaunch after the hold
	running, firstStart, _ := e.Encoder()
	if !running {
		t.Fatal("no encoder published")
	}
	hold := time.Now().Add(4 * time.Second).Unix()
	_ = os.WriteFile(files.RestartHold(), []byte(strconv.FormatInt(hold, 10)), 0o644)
	e.StopEncoder()
	if r, _, _ := e.Encoder(); r {
		t.Fatal("encoder still running after StopEncoder")
	}
	waitFor(t, "relaunch after the hold", 45*time.Second, func() bool { r, s, _ := e.Encoder(); return r && s.After(firstStart) })
	if _, s, _ := e.Encoder(); s.Unix() < hold-1 {
		t.Fatalf("relaunched %ds before the hold expired", hold-s.Unix())
	}
	if !strings.Contains(logs.String(), "managed restart") || mode() != "normal" {
		t.Fatal("not treated as a managed restart")
	}
	waitFor(t, "on air after the managed restart", 30*time.Second, onAir)

	ps, _ := exec.Command("ps", "-eo", "args").Output()
	if runtime.GOOS == "windows" {
		ps, _ = exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Get-CimInstance Win32_Process | ForEach-Object { $_.CommandLine }").Output()
	}
	for _, secret := range []string{"itestkey-123456", "campass99"} {
		for _, line := range strings.Split(string(ps), "\n") {
			if strings.Contains(line, secret) && !strings.Contains(line, "ffprobe") && !strings.Contains(line, "18555/camsrc") {
				t.Fatalf("secret in a command line: %s", line)
			}
		}
		if strings.Contains(logs.String(), secret) {
			t.Fatal("secret in the log")
		}
	}
	ev, _ := os.ReadFile(filepath.Join(cfgDir, "events.jsonl"))
	for _, want := range []string{"camera_down", "fallback_exit", "encoder_start"} {
		if !strings.Contains(string(ev), want) {
			t.Fatal(fmt.Sprintf("missing event %s in %s", want, ev))
		}
	}
}
