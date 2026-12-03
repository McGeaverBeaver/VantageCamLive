package admin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// AudioAPI is the small audio control API on port 9998, a port of
// audio_api.py: GET /health, GET /audio/status, POST /audio/{mute,unmute,
// toggle,music}. With an audio_api_key secret set, requests need it in the
// X-API-Key header; without one the API is open, as before.
type AudioAPI struct {
	Dir    string
	Key    func() string
	Engine interface{ Restart(string) (bool, string) }
	Logf   func(string)
	Addr   string // AUDIO_API_BIND; ":9998" on Docker, "127.0.0.1:9998" on Windows
}

func (a *AudioAPI) file() string { return filepath.Join(a.Dir, "audio_mode") }

func (a *AudioAPI) mode() string {
	m := readText(a.file(), "muted")
	if m != "muted" && m != "unmuted" && m != "music" {
		return "muted"
	}
	return m
}

func (a *AudioAPI) set(mode string) {
	_ = os.WriteFile(a.file(), []byte(mode), 0o644)
	// The BRB keep-alive ignores audio modes: the saved mode applies when the
	// camera stream returns.
	if readText(filepath.Join(a.Dir, "stream_mode"), "") == "fallback" {
		return
	}
	if a.Engine != nil {
		a.Engine.Restart("audio -> " + mode)
	}
}

func audioJSON(w http.ResponseWriter, v any, status int) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (a *AudioAPI) authorized(r *http.Request) bool {
	key := ""
	if a.Key != nil {
		key = a.Key()
	}
	if key == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-API-Key")), []byte(key)) == 1
}

func status(mode string) map[string]any {
	return map[string]any{"audio": mode, "muted": mode == "muted", "music": mode == "music"}
}

// ServeHTTP answers the audio routes.
func (a *AudioAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.RequestURI()
	if r.Method == http.MethodGet && path == "/health" {
		audioJSON(w, map[string]any{"status": "ok"}, 200)
		return
	}
	if !a.authorized(r) {
		audioJSON(w, map[string]any{"error": "Unauthorized"}, 401)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if path == "/audio/status" {
			audioJSON(w, status(a.mode()), 200)
			return
		}
	case http.MethodPost:
		var mode string
		switch path {
		case "/audio/mute":
			mode = "muted"
		case "/audio/unmute":
			mode = "unmuted"
		case "/audio/music":
			mode = "music"
		case "/audio/toggle":
			mode = "muted"
			if a.mode() == "muted" {
				mode = "unmuted"
			}
		}
		if mode != "" {
			a.set(mode)
			audioJSON(w, status(mode), 200)
			return
		}
	}
	audioJSON(w, map[string]any{"error": "Not found"}, 404)
}

// DefaultAudioAddr is the audio API's address when AUDIO_API_BIND is unset.
func DefaultAudioAddr() string {
	if v := os.Getenv("AUDIO_API_BIND"); v != "" {
		return v
	}
	if runtime.GOOS == "windows" {
		return "127.0.0.1:9998"
	}
	return ":9998"
}

// Run serves until ctx ends.
func (a *AudioAPI) Run(ctx context.Context) error {
	if !exists(a.file()) {
		_ = os.WriteFile(a.file(), []byte("muted"), 0o644)
	}
	addr := a.Addr
	if addr == "" {
		addr = DefaultAudioAddr()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: a, ReadHeaderTimeout: 15 * time.Second}
	if a.Logf != nil {
		a.Logf("[Audio API] Server started on port " + addr)
		if a.Key == nil || a.Key() == "" {
			a.Logf("[Audio API] WARNING: No API Key set. API is open to everyone.")
		} else {
			a.Logf("[Audio API] Secured with API Key protection")
		}
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
