// Package relays prepares the two local relays that keep credentials out of
// FFmpeg's command line, a port of relays.py.
//
//   - Camera: MediaMTX pulls the camera with the credentials from its own
//     config file and re-serves it, credential-free and on loopback only, at
//     rtsp://127.0.0.1:8554/cam.
//   - Outputs: the RTMP relay (package rtmprelay) forwards
//     rtmp://127.0.0.1:<port>/vcl/<token> to YouTube and each simulcast
//     target, adding the real key in memory.
//
// The MediaMTX config lives in a private runtime folder, never in the config
// folder.
package relays

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/rtmprelay"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
)

const (
	CameraPath = "cam"
	LocalPath  = "live"
	RTSPPort   = 8554
	LocalApp   = "vcl"
)

// DefaultAdminPasswords are refused for the WebUI and the RTSP output.
var DefaultAdminPasswords = map[string]bool{"": true, "your_secure_password": true, "change_me_please": true}

// Options are the non-secret settings the relays depend on.
type Options struct {
	CameraRelay     string // auto (default) | false
	EnableLocal     bool   // ENABLE_LOCAL_STREAM: serve the preview to other devices
	AdminUser       string
	YouTubeURL      string
	TLSVerify       bool
	RelayPortBase   int
	RuntimeDir      string
	LocalListenAddr string // address the preview RTSP server binds to when EnableLocal ("" = all)
}

// OptionsFromEnv reads the same variables as relays.py.
func OptionsFromEnv() Options {
	base, err := strconv.Atoi(os.Getenv("RTMP_RELAY_PORT_BASE"))
	if err != nil || base <= 0 {
		base = 19350
	}
	user := os.Getenv("ADMIN_USER")
	if user == "" {
		user = "cam_admin"
	}
	mode := os.Getenv("CAMERA_RELAY")
	if mode == "" {
		mode = "auto"
	}
	return Options{
		CameraRelay:   mode,
		EnableLocal:   envBool("ENABLE_LOCAL_STREAM", false),
		AdminUser:     user,
		YouTubeURL:    os.Getenv("YOUTUBE_URL"),
		TLSVerify:     envBool("RTMP_TLS_VERIFY", true),
		RelayPortBase: base,
		RuntimeDir:    paths.RuntimeDir(),
	}
}

func envBool(name string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// Relays computes relay settings from the secrets store.
type Relays struct {
	Store *secrets.Store
	Opt   Options
}

// MediaMTXConf is the MediaMTX config path.
func (r *Relays) MediaMTXConf() string { return filepath.Join(r.Opt.RuntimeDir, "mediamtx.yml") }

func (r *Relays) tokenFile() string { return filepath.Join(r.Opt.RuntimeDir, "relay_token") }

// CameraRelayEnabled: auto relays whenever there is a camera URL. false lets
// FFmpeg read the camera directly, but only for a URL without credentials.
func (r *Relays) CameraRelayEnabled() bool {
	url := r.Store.Get("rtsp_source")
	if url == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.Opt.CameraRelay)) {
	case "false", "off", "no", "0":
		u, p := secrets.URLCredentials(url)
		return u != "" || p != ""
	}
	return true
}

// CameraInputURL is what FFmpeg reads. It is "" when there is no camera, and
// never a URL with credentials.
func (r *Relays) CameraInputURL() string {
	if r.CameraRelayEnabled() {
		return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", RTSPPort, CameraPath)
	}
	url := r.Store.Get("rtsp_source")
	if u, p := secrets.URLCredentials(url); u != "" || p != "" {
		return ""
	}
	return url
}

// LocalOutputURL is where the preview encoder publishes.
func LocalOutputURL() string { return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", RTSPPort, LocalPath) }

// token is a per-boot placeholder the encoder publishes with. It is not a
// credential: it only works from loopback and changes every start.
func (r *Relays) token() (string, error) {
	if b, err := os.ReadFile(r.tokenFile()); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	}
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	t := "vcl-" + hex.EncodeToString(raw)
	return t, writePrivate(r.Opt.RuntimeDir, r.tokenFile(), t+"\n")
}

// ResetToken forgets the token so the next start gets a new one.
func (r *Relays) ResetToken() { _ = os.Remove(r.tokenFile()) }

type namedURL struct{ name, url string }

func (r *Relays) upstreams() []namedURL {
	var out []namedURL
	if key := r.Store.Get("youtube_key"); key != "" {
		out = append(out, namedURL{"youtube", secrets.YouTubeTarget(r.Opt.YouTubeURL, key)})
	}
	for i, u := range secrets.SplitURLList(r.Store.Get("simulcast_urls")) {
		out = append(out, namedURL{fmt.Sprintf("simulcast%d", i+1), u})
	}
	return out
}

// Destinations returns the RTMP relay destinations and the names of any
// outputs skipped because they are not rtmp/rtmps URLs.
func (r *Relays) Destinations() ([]rtmprelay.Destination, []string, error) {
	tok, err := r.token()
	if err != nil {
		return nil, nil, err
	}
	var dests []rtmprelay.Destination
	var skipped []string
	for i, u := range r.upstreams() {
		p, ok := secrets.RTMPSplit(u.url)
		if !ok {
			skipped = append(skipped, u.name)
			continue
		}
		dests = append(dests, rtmprelay.Destination{
			Name: u.name, ListenPort: r.Opt.RelayPortBase + i, Token: fmt.Sprintf("%s-%d", tok, i),
			LocalApp: LocalApp, TLSVerify: r.Opt.TLSVerify,
			Upstream: rtmprelay.Upstream{Scheme: p.Scheme, Host: p.Host, Port: p.Port, App: p.App, Playpath: p.Playpath},
		})
	}
	return dests, skipped, nil
}

// MediaMTXConfig builds the MediaMTX configuration.
func (r *Relays) MediaMTXConfig() map[string]any {
	adminPass := r.Store.Get("admin_pass")
	if adminPass == "" {
		adminPass = "your_secure_password"
	}
	users := []any{map[string]any{
		// Loopback only, no password: the encoders on this machine.
		"user": "any", "pass": "", "ips": []string{"127.0.0.1", "::1"},
		"permissions": []any{
			map[string]any{"action": "read", "path": CameraPath},
			map[string]any{"action": "publish", "path": LocalPath},
			map[string]any{"action": "read", "path": LocalPath},
		},
	}}
	if r.Opt.EnableLocal {
		users = append(users, map[string]any{"user": r.Opt.AdminUser, "pass": adminPass, "ips": []string{},
			"permissions": []any{map[string]any{"action": "publish"}, map[string]any{"action": "read"}}})
	}
	pathsConf := map[string]any{}
	if cam := r.Store.Get("rtsp_source"); cam != "" && r.CameraRelayEnabled() {
		pathsConf[CameraPath] = map[string]any{
			"source":        cam,
			"rtspTransport": "tcp",
			// Always connected: an encoder start finds the camera ready (or
			// fails fast with 404 when it is down).
			"sourceOnDemand": false,
		}
	}
	pathsConf["all_others"] = map[string]any{}
	addr := fmt.Sprintf("127.0.0.1:%d", RTSPPort)
	if r.Opt.EnableLocal {
		addr = fmt.Sprintf("%s:%d", r.Opt.LocalListenAddr, RTSPPort)
	}
	conf := map[string]any{
		"logLevel": "warn", "logDestinations": []string{"stdout"},
		"readTimeout": "60s", "writeTimeout": "60s",
		"rtsp": true, "rtspAddress": addr,
		"rtmp": false, "hls": false, "webrtc": false, "srt": false,
		// Media-over-QUIC, on by default since MediaMTX 1.16 (:8892/:8893)
		"moq": false,
		// The API would hand the camera URL (with its password) to any local
		// caller; nothing uses it.
		"api": false, "metrics": false, "pprof": false, "playback": false,
		"authMethod": "internal", "authInternalUsers": users,
		"paths": pathsConf,
	}
	if !r.Opt.EnableLocal {
		conf["rtspTransports"] = []string{"tcp"}
	}
	return conf
}

// RenderMediaMTX writes the MediaMTX config. JSON is valid YAML and escapes
// every character a password can contain. An identical file is not
// rewritten, since MediaMTX reloads (and bounces the camera) on any change.
func (r *Relays) RenderMediaMTX() error {
	b, err := json.MarshalIndent(r.MediaMTXConfig(), "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(r.Opt.RuntimeDir, r.MediaMTXConf(), string(b)+"\n")
}

// Facts are the non-secret values the supervisor needs.
type Facts struct {
	RTSPConfigured     bool
	RTSPHost           string
	RTSPPort           int
	CameraRelay        bool
	CameraInputURL     string
	LocalOutputURL     string
	AdminPassIsDefault bool
	HasYouTubeKey      bool
	Destinations       []rtmprelay.Destination
	Skipped            []string
	YouTubeLocalURL    string   // loopback URL the encoder publishes YouTube to
	SimulcastLocalURLs []string // loopback URLs for each simulcast target
}

// Render writes the MediaMTX config and returns the facts and destinations.
func (r *Relays) Render() (Facts, error) {
	if err := r.RenderMediaMTX(); err != nil {
		return Facts{}, err
	}
	dests, skipped, err := r.Destinations()
	if err != nil {
		return Facts{}, err
	}
	cam := r.Store.Get("rtsp_source")
	host, port := secrets.RTSPHostPort(cam)
	if host == "" {
		host = "localhost"
	}
	f := Facts{
		RTSPConfigured: cam != "", RTSPHost: host, RTSPPort: port,
		CameraRelay: r.CameraRelayEnabled(), LocalOutputURL: LocalOutputURL(),
		AdminPassIsDefault: DefaultAdminPasswords[r.Store.Get("admin_pass")],
		HasYouTubeKey:      r.Store.Get("youtube_key") != "",
		Destinations:       dests, Skipped: skipped,
	}
	if cam != "" {
		f.CameraInputURL = r.CameraInputURL()
	}
	for _, d := range dests {
		if d.Name == "youtube" {
			f.YouTubeLocalURL = d.LocalURL()
		} else {
			f.SimulcastLocalURLs = append(f.SimulcastLocalURLs, d.LocalURL())
		}
	}
	return f, nil
}

func writePrivate(dir, path, text string) error {
	if b, err := os.ReadFile(path); err == nil && string(b) == text {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	f, err := os.CreateTemp(dir, ".tmp.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_ = f.Chmod(0o600)
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
