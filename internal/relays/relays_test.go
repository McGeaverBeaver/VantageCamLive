package relays

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
)

func setup(t *testing.T) *Relays {
	t.Helper()
	dir := t.TempDir()
	s := &secrets.Store{File: filepath.Join(dir, "secrets.json"), Getenv: func(string) string { return "" }}
	return &Relays{Store: s, Opt: Options{CameraRelay: "auto", AdminUser: "cam_admin", TLSVerify: true,
		RelayPortBase: 19350, RuntimeDir: filepath.Join(dir, "run")}}
}

func TestRenderKeepsSecretsOutOfFacts(t *testing.T) {
	r := setup(t)
	_ = r.Store.Set("rtsp_source", "rtsp://admin:camPW99@192.168.1.20:554/stream1")
	_ = r.Store.Set("youtube_key", "abcd-efgh-ijkl-mnop")
	_ = r.Store.Set("simulcast_urls", "rtmp://live.twitch.tv/app/live_9876")
	f, err := r.Render()
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(struct {
		A string
		B []string
		C string
	}{f.CameraInputURL, f.SimulcastLocalURLs, f.YouTubeLocalURL})
	for _, leak := range []string{"camPW99", "abcd-efgh", "live_9876"} {
		if strings.Contains(string(blob), leak) {
			t.Fatal(leak)
		}
	}
	if f.CameraInputURL != "rtsp://127.0.0.1:8554/cam" || f.RTSPHost != "192.168.1.20" || f.RTSPPort != 554 {
		t.Fatal(f)
	}
	if !strings.HasPrefix(f.YouTubeLocalURL, "rtmp://127.0.0.1:19350/vcl/vcl-") || len(f.SimulcastLocalURLs) != 1 ||
		!strings.HasPrefix(f.SimulcastLocalURLs[0], "rtmp://127.0.0.1:19351/vcl/") {
		t.Fatal(f.YouTubeLocalURL, f.SimulcastLocalURLs)
	}
	if len(f.Skipped) != 0 {
		t.Fatal(f.Skipped)
	}
	if f.Destinations[0].Upstream.Playpath != "abcd-efgh-ijkl-mnop" || f.Destinations[0].Upstream.Scheme != "rtmp" {
		t.Fatal(f.Destinations[0])
	}

	conf, _ := os.ReadFile(r.MediaMTXConf())
	var parsed map[string]any
	if err := json.Unmarshal(conf, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["rtspAddress"] != "127.0.0.1:8554" || parsed["api"] != false {
		t.Fatal(parsed)
	}
	cam := parsed["paths"].(map[string]any)["cam"].(map[string]any)
	if cam["source"] != "rtsp://admin:camPW99@192.168.1.20:554/stream1" {
		t.Fatal(cam)
	}
}

func TestTokenStableUntilReset(t *testing.T) {
	r := setup(t)
	_ = r.Store.Set("youtube_key", "abcd-efgh-ijkl-mnop")
	a, _, _ := r.Destinations()
	b, _, _ := r.Destinations()
	if a[0].Token != b[0].Token {
		t.Fatal("token changed")
	}
	r.ResetToken()
	c, _, _ := r.Destinations()
	if c[0].Token == a[0].Token {
		t.Fatal("token not reset")
	}
}

func TestCameraRelayOff(t *testing.T) {
	r := setup(t)
	r.Opt.CameraRelay = "false"
	_ = r.Store.Set("rtsp_source", "rtsp://192.168.1.5:554/stream")
	if r.CameraRelayEnabled() || r.CameraInputURL() != "rtsp://192.168.1.5:554/stream" {
		t.Fatal("plain URL should be read directly")
	}
	_ = r.Store.Set("rtsp_source", "rtsp://u:pw@192.168.1.5/stream")
	if !r.CameraRelayEnabled() {
		t.Fatal("credentialed URL must use the relay")
	}
}

func TestLocalStreamOpensPreview(t *testing.T) {
	r := setup(t)
	r.Opt.EnableLocal = true
	_ = r.Store.Set("admin_pass", "a-real-password")
	conf := r.MediaMTXConfig()
	if conf["rtspAddress"] != ":8554" {
		t.Fatal(conf["rtspAddress"])
	}
	if _, has := conf["rtspTransports"]; has {
		t.Fatal("UDP should be allowed for LAN viewers")
	}
	users := conf["authInternalUsers"].([]any)
	if len(users) != 2 || users[1].(map[string]any)["pass"] != "a-real-password" {
		t.Fatal(users)
	}
}
