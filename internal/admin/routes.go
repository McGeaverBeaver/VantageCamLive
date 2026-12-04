package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/homeassistant"
	"github.com/McGeaverBeaver/VantageCamLive/internal/lakefacts"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/scenes"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/youtube"
)

// ---------------------------------------------------------------- GET

func (s *Server) routeGet(w http.ResponseWriter, r *http.Request) {
	path, query := r.URL.Path, r.URL.Query()
	ctx := r.Context()
	if path == "/api/health" {
		sendJSON(w, obj{"status": "ok"}, 200)
		return
	}
	if path == "/login" {
		s.serveLogin(w, r)
		return
	}
	if isSetupPath(path) {
		s.handleSetup(w, r)
		return
	}
	if (path == "/" || path == "/index.html") && s.Wizard.Enabled && !s.PasswordUsable() &&
		(localRequest(r) || s.setupCode() != "") {
		// First start: the wizard creates the login (on a headless Linux
		// install, after the setup code).
		w.Header().Set("Location", "/setup")
		sendBytes(w, nil, "text/plain", 302, "")
		return
	}
	via, sess := s.authenticate(w, r)
	if via == viaNone {
		return
	}
	switch {
	case path == "/" || path == "/index.html":
		s.serveUI(w)
	case path == "/api/auth/session":
		sendJSON(w, obj{"user": s.adminUser(), "via": string(via), "login_disabled": s.loginDisabled(),
			"remember": sess != nil && sess.Remember}, 200)
	case path == "/api/encoder":
		sendJSON(w, s.encoderView(), 200)
	case path == "/api/status":
		sendJSON(w, s.buildStatus(ctx), 200)
	case path == "/api/secrets":
		sendJSON(w, s.secretsView(), 200)
	case path == "/api/config":
		sendJSON(w, s.configView(), 200)
	case path == "/api/vertical":
		sendJSON(w, s.verticalView(), 200)
	case path == "/api/preview/stream":
		s.servePreviewStream(w, r)
	case path == "/api/preview/snapshot":
		s.preview.touch()
		data, err := os.ReadFile(s.preview.jpg())
		if err != nil {
			sendJSON(w, obj{"error": "no frame yet", "running": s.preview.Status()["running"]}, 404)
			return
		}
		sendBytes(w, data, "image/jpeg", 200, "")
	case path == "/api/metrics/history":
		sendJSON(w, obj{"interval": metricsInterval.Seconds(), "samples": s.metrics.history()}, 200)
	case path == "/api/events":
		limit := qInt(query, "limit", 60, 1, 500)
		evs := s.Events.Read(limit, 0, nil)
		sendJSON(w, obj{"events": nonNil(evs)}, 200)
	case path == "/api/youtube/broadcast":
		sendJSON(w, s.youtubeInfo(ctx, true), 200)
	case path == "/api/youtube/diag":
		if s.YouTube == nil {
			sendJSON(w, obj{"error": "diagnostics failed: YouTube is not set up"}, 500)
			return
		}
		sendJSON(w, s.YouTube.Diagnostics(ctx), 200)
	case path == "/api/scenes":
		sendJSON(w, s.scenePayload(), 200)
	case path == "/api/schedule":
		sendJSON(w, s.Schedule.Status(ctx), 200)
	case path == "/api/ha":
		sendJSON(w, s.haPayload(), 200)
	case path == "/api/scenes/card":
		s.serveSceneCard(w, query.Get("id"))
	case path == "/api/program/still":
		s.serveBusStill(w, r)
	case path == "/api/layout":
		sendJSON(w, s.layoutView(), 200)
	case path == "/api/facts":
		sendJSON(w, s.Facts.View(ctx), 200)
	case path == "/api/facts/leaderboard.png":
		s.serveLeaderboard(w)
	case path == "/api/facts/sample":
		s.serveFactsSample(w, r)
	case path == "/api/sponsors":
		sendJSON(w, s.Sponsors.Report(qInt(query, "days", 30, 1, 365)), 200)
	case path == "/api/sponsors/report.csv":
		body := []byte(s.Sponsors.CSV(qInt(query, "days", 30, 1, 365)))
		h := w.Header()
		h.Set("Content-Type", "text/csv; charset=utf-8")
		h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="sponsor-airtime-%s.csv"`, s.now().Format("20060102")))
		h.Set("Content-Length", fmt.Sprint(len(body)))
		securityHeaders(h)
		w.WriteHeader(200)
		_, _ = w.Write(body)
	case path == "/api/ads":
		sendJSON(w, obj{"ads": s.listAds(), "slots": sponsors.Slots, "modes": sponsors.Modes}, 200)
	case path == "/api/ads/image":
		p := s.safeAdPath(query.Get("slot"), query.Get("mode"), query.Get("name"))
		data, err := os.ReadFile(p)
		if p == "" || err != nil {
			sendJSON(w, obj{"error": "not found"}, 404)
			return
		}
		sendBytes(w, data, mimeOf(p), 200, "max-age=30")
	case strings.HasPrefix(path, "/api/overlay/"):
		s.serveOverlay(w, path[strings.LastIndex(path, "/")+1:])
	case path == "/api/logs":
		s.serveLogs(w, query.Get("name"), qInt(query, "lines", 200, 10, 1000))
	default:
		sendJSON(w, obj{"error": "not found"}, 404)
	}
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func mimeOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".html":
		return "text/html; charset=utf-8"
	}
	return "application/octet-stream"
}

func (s *Server) serveUI(w http.ResponseWriter) {
	for _, c := range s.UIFile {
		if data, err := os.ReadFile(c); err == nil {
			sendBytes(w, data, "text/html; charset=utf-8", 200, "")
			return
		}
	}
	if len(s.UI) > 0 {
		sendBytes(w, s.UI, "text/html; charset=utf-8", 200, "")
		return
	}
	sendJSON(w, obj{"error": "admin_ui.html not found"}, 500)
}

func (s *Server) serveOverlay(w http.ResponseWriter, name string) {
	files := map[string]string{
		"weather":       "weather_combined.png",
		"weather_flash": "weather_combined_flash.png",
		"tl":            "current_ad_tl.png",
		"tr":            "current_ad_tr.png",
		"fallback":      "fallback.png",
		"facts":         "facts_overlay.png",
	}
	f, ok := files[name]
	var data []byte
	var err error
	if ok {
		data, err = os.ReadFile(s.p(f))
	}
	if !ok || err != nil {
		sendJSON(w, obj{"error": "overlay not available"}, 404)
		return
	}
	sendBytes(w, data, "image/png", 200, "")
}

func (s *Server) serveLogs(w http.ResponseWriter, name string, lines int) {
	if name == "" {
		name = "watchdog"
	}
	files := s.logFiles()
	path, ok := files[name]
	if !ok {
		avail := []string{"watchdog", "ffmpeg", "weather"}
		sendJSON(w, obj{"error": fmt.Sprintf("unknown log '%s'", name), "available": avail}, 404)
		return
	}
	if !exists(path) {
		sendJSON(w, obj{"name": name, "lines": []string{}, "note": "log file does not exist yet"}, 200)
		return
	}
	tail, err := tailLines(path, lines)
	if err != nil {
		sendJSON(w, obj{"error": err.Error()}, 500)
		return
	}
	sendJSON(w, obj{"name": name, "lines": tail}, 200)
}

// servePreviewStream is a multipart/x-mixed-replace MJPEG stream of the
// preview's frame file.
func (s *Server) servePreviewStream(w http.ResponseWriter, r *http.Request) {
	if run, _ := s.preview.Status()["running"].(bool); !run {
		sendJSON(w, obj{"error": "preview not running"}, 409)
		return
	}
	const boundary = "vantagecamframe"
	h := w.Header()
	h.Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	securityHeaders(h)
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	s.preview.addViewer(1)
	defer s.preview.addViewer(-1)
	var last time.Time
	misses := 0
	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		s.preview.touch()
		if run, _ := s.preview.Status()["running"].(bool); !run {
			return
		}
		var mtime time.Time
		if fi, err := os.Stat(s.preview.jpg()); err == nil {
			mtime = fi.ModTime()
		}
		if mtime.After(last) {
			last, misses = mtime, 0
			frame, err := os.ReadFile(s.preview.jpg())
			if err == nil && len(frame) >= 2 && frame[0] == 0xff && frame[1] == 0xd8 {
				if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", boundary, len(frame)); err != nil {
					return
				}
				if _, err := w.Write(append(frame, '\r', '\n')); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		} else {
			misses++
			if misses > 300 { // ~30 s without a new frame
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *Server) serveSceneCard(w http.ResponseWriter, id string) {
	if _, ok := s.Scenes.Load().Scenes[id]; !scenes.ValidID(id) || !ok {
		sendJSON(w, obj{"error": "unknown scene"}, 404)
		return
	}
	p := s.Scenes.ScenePNG(id)
	if !exists(p) {
		if err := s.Scenes.RenderScene(id); err != nil {
			sendJSON(w, obj{"error": "scene could not be rendered"}, 500)
			return
		}
	}
	data, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, obj{"error": "scene could not be rendered"}, 500)
		return
	}
	sendBytes(w, data, "image/png", 200, "no-store")
}

func (s *Server) serveBusStill(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	v := s.Scenes.View()
	target := v.Preview
	if q(query, "bus", "pvw") == "pgm" {
		target = v.Program
	}
	if o := query.Get("target"); o != "" {
		if _, ok := v.Scenes[o]; o != "live" && !ok {
			sendJSON(w, obj{"error": "unknown scene"}, 404)
			return
		}
		target = o
	}
	data, detail := s.composeStill(r.Context(), target)
	if data == nil {
		sendJSON(w, obj{"error": detail}, 503)
		return
	}
	sendBytes(w, data, "image/jpeg", 200, "no-store")
}

func (s *Server) serveLeaderboard(w http.ResponseWriter) {
	set := s.Facts.Store.LoadSettings()
	rows := s.Facts.Store.Leaderboard(set.LeaderboardSize)
	if len(rows) == 0 {
		rows = []lakefacts.Player{{Name: "Your top player", Points: 120},
			{Name: "Second place", Points: 95}, {Name: "Third place", Points: 60}}
	}
	box := s.Layout.Load()["facts"]
	var buf bytes.Buffer
	_ = png.Encode(&buf, lakefacts.RenderLeaderboard(rows, box.W, box.H, set))
	sendBytes(w, buf.Bytes(), "image/png", 200, "")
}

func (s *Server) serveFactsSample(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	dim := func(k string, def, hi int) int {
		var f float64
		if _, err := fmt.Sscanf(q(query, k, fmt.Sprint(def)), "%g", &f); err != nil {
			return def
		}
		return max(64, min(hi, int(f)))
	}
	wd, ht := dim("w", 1100, layout.CanvasW), dim("h", 420, layout.CanvasH)
	it := s.Facts.Store.SampleItem()
	img := lakefacts.RenderCard(&it, wd, ht, s.Facts.Store.LoadSettings(), "show", false, nil)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	sendBytes(w, buf.Bytes(), "image/png", 200, "")
}

// ---------------------------------------------------------------- sponsors (ads)

var safeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._()-]{0,120}$`)

var adExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}

func validSlotMode(slot, mode string) bool {
	ok1, ok2 := false, false
	for _, x := range sponsors.Slots {
		ok1 = ok1 || x == slot
	}
	for _, x := range sponsors.Modes {
		ok2 = ok2 || x == mode
	}
	return ok1 && ok2
}

func (s *Server) adDir(slot, mode string) string {
	if !validSlotMode(slot, mode) {
		return ""
	}
	d := filepath.Join(s.Sponsors.AdsDir(), slot, mode)
	_ = os.MkdirAll(d, 0o755)
	return d
}

func baseName(name string) string {
	// os.path.basename on a POSIX path: only "/" separates.
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name
}

func (s *Server) safeAdPath(slot, mode, name string) string {
	dir := s.adDir(slot, mode)
	if dir == "" {
		return ""
	}
	name = baseName(name)
	if !safeNameRE.MatchString(name) || strings.Contains(name, "\\") || !adExt[strings.ToLower(filepath.Ext(name))] {
		return ""
	}
	// Resolve the folder first, then the file inside it: on Windows the
	// temp folder can carry a short (8.3) name that only the folder's
	// resolution expands, and a file that does not exist yet cannot be
	// resolved at all.
	root, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	p := filepath.Join(root, name)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if !strings.HasPrefix(p, root+string(os.PathSeparator)) {
		return ""
	}
	return p
}

func (s *Server) listAds() obj {
	out := obj{}
	for _, slot := range sponsors.Slots {
		modes := obj{}
		for _, mode := range sponsors.Modes {
			files := []obj{}
			dir := s.adDir(slot, mode)
			entries, _ := os.ReadDir(dir)
			names := []string{}
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, n := range names {
				fi, err := os.Stat(filepath.Join(dir, n))
				if err != nil || !fi.Mode().IsRegular() || !adExt[strings.ToLower(filepath.Ext(n))] {
					continue
				}
				files = append(files, obj{"name": n, "bytes": fi.Size(), "modified": fi.ModTime().Unix()})
			}
			modes[mode] = files
		}
		out[slot] = modes
	}
	return out
}

// ---------------------------------------------------------------- POST

func (s *Server) routePost(w http.ResponseWriter, r *http.Request) {
	if isSetupPath(r.URL.Path) {
		s.handleSetup(w, r)
		return
	}
	if r.URL.Path == "/api/auth/login" {
		s.handleLogin(w, r)
		return
	}
	via, _ := s.authenticate(w, r)
	if via == viaNone {
		return
	}
	path, query := r.URL.Path, r.URL.Query()
	ctx := r.Context()
	switch {
	case path == "/api/auth/logout":
		s.handleLogout(w, r)
	case path == "/api/secrets":
		// JSON only: a cross-site form cannot send application/json without
		// a CORS preflight, which this server never grants.
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if strings.ToLower(ct) != "application/json" {
			sendJSON(w, obj{"ok": false, "message": "send application/json"}, 415)
			return
		}
		data := readBody(r, 64*1024)
		var req map[string]any
		if data == nil || json.Unmarshal(orEmpty(data), &req) != nil || req == nil {
			sendJSON(w, obj{"ok": false, "message": "invalid JSON"}, 400)
			return
		}
		name := str(req["name"])
		ok, msg, status := s.replaceSecret(name, req["value"])
		if ok && name == "admin_pass" && via == viaSession {
			// Every session ends with the old password; keep this browser
			// logged in with a fresh one.
			s.startSession(w, r, false)
		}
		sendJSON(w, merge(obj{"ok": ok, "message": msg}, s.secretsView()), status)
	case path == "/api/encoder":
		s.handleEncoderPost(w, r)
	case path == "/api/encoder/test":
		s.runEncoderTest(w, r, 0, 0, 0)
	case path == "/api/preview/start":
		ok, msg := s.preview.Start(q(query, "source", "auto"))
		status := 200
		if !ok {
			status = 409
		}
		sendJSON(w, obj{"ok": ok, "message": msg, "preview": s.preview.Status()}, status)
	case path == "/api/preview/stop":
		msg := "preview was not running"
		if s.preview.Stop() {
			msg = "preview stopped"
		}
		sendJSON(w, obj{"ok": true, "message": msg, "preview": s.preview.Status()}, 200)
	case strings.HasPrefix(path, "/api/audio/"):
		mode := path[strings.LastIndex(path, "/")+1:]
		if mode == "toggle" {
			mode = "muted"
			if readText(s.p("audio_mode"), "muted") == "muted" {
				mode = "unmuted"
			}
		}
		ok, msg := s.setAudio(mode)
		status := 200
		if !ok {
			status = 400
		}
		sendJSON(w, obj{"ok": ok, "message": msg, "audio": mode}, status)
	case path == "/api/stream/start":
		sendJSON(w, obj{"ok": true, "message": s.Engine.StartBroadcast()}, 200)
	case path == "/api/stream/stop":
		sendJSON(w, obj{"ok": true, "message": s.Engine.StopBroadcast()}, 200)
	case path == "/api/youtube/privacy":
		s.handlePrivacy(w, r)
	case path == "/api/stream/restart":
		ok, msg := s.Engine.Restart("manual restart from WebUI")
		status := 200
		if !ok {
			status = 409
		}
		sendJSON(w, obj{"ok": ok, "message": msg}, status)
	case path == "/api/stream/retry-now":
		if s.Engine.Paused() {
			sendJSON(w, obj{"ok": false, "message": "The broadcast is stopped - press Start instead"}, 409)
			return
		}
		s.Engine.Nudge()
		sendJSON(w, obj{"ok": true, "message": "Backoff cancelled - the encoder will respawn within a couple of seconds"}, 200)
	case path == "/api/weather/refresh":
		ok, msg := false, "the weather overlay is turned off"
		if s.Weather != nil {
			ok, msg = s.Weather(ctx)
		}
		status := 200
		if !ok {
			status = 409
		}
		sendJSON(w, obj{"ok": ok, "message": msg}, status)
	case path == "/api/ingest/check":
		if s.Ingest == nil {
			sendJSON(w, obj{"error": "probe failed: not available"}, 500)
			return
		}
		res := toPlain(s.Ingest(ctx, s.Cfg.YouTubeURL))
		m, _ := res.(map[string]any)
		if m == nil {
			m = obj{}
		}
		m["stream_key"] = s.inspectStreamKey()
		sendJSON(w, m, 200)
	case path == "/api/layout":
		s.handleLayoutSave(w, r)
	case path == "/api/vertical":
		s.handleVerticalSave(w, r)
	case path == "/api/layout/reset":
		saved, err := s.Layout.Save(s.Layout.Defaults())
		if err != nil {
			sendJSON(w, obj{"error": fmt.Sprintf("could not save the layout: %v", err)}, 500)
			return
		}
		s.preview.Stop()
		sendJSON(w, obj{"ok": true, "message": "layout reset to defaults", "overlays": saved}, 200)
	case path == "/api/program":
		s.handleTake(w, r)
	case path == "/api/program/preview":
		s.handleSetPreview(w, r)
	case path == "/api/schedule":
		s.handleScheduleSave(w, r)
	case path == "/api/ha/rules":
		s.handleRulesSave(w, r)
	case path == "/api/ha/test":
		res := homeassistant.TestConnection(ctx, s.HA, nil)
		var ver any
		if res.Version != "" {
			ver = res.Version
		}
		status := 200
		if !res.OK {
			status = 502
		}
		sendJSON(w, obj{"ok": res.OK, "message": res.Message, "ha_version": ver}, status)
	case path == "/api/scenes/save":
		s.handleSceneSave(w, r)
	case path == "/api/scenes/delete":
		s.handleSceneDelete(w, r)
	case path == "/api/scenes/fallback":
		s.handleSceneNominate(w, r, true)
	case path == "/api/scenes/away":
		s.handleSceneNominate(w, r, false)
	case path == "/api/scenes/background":
		s.handleSceneBackground(w, r)
	case path == "/api/sponsors/schedule":
		s.handleSponsorSchedule(w, r)
	case strings.HasPrefix(path, "/api/facts/"):
		s.handleFacts(w, r, strings.TrimPrefix(path, "/api/facts/"))
	case path == "/api/ads/upload":
		s.handleAdUpload(w, r)
	case path == "/api/ads/delete":
		s.handleAdDelete(w, r)
	default:
		sendJSON(w, obj{"error": "not found"}, 404)
	}
}

func orEmpty(b []byte) []byte {
	if len(bytes.TrimSpace(b)) == 0 {
		return []byte("{}")
	}
	return b
}

func (s *Server) setAudio(mode string) (bool, string) {
	if mode != "muted" && mode != "unmuted" && mode != "music" {
		return false, "invalid mode"
	}
	if err := os.WriteFile(s.p("audio_mode"), []byte(mode), 0o644); err != nil {
		return false, fmt.Sprintf("could not save the mode: %v", err)
	}
	// The BRB keep-alive ignores audio modes; the saved mode applies when
	// the camera returns.
	if readText(s.p("stream_mode"), "") == "fallback" {
		return true, "Mode saved; applies when the camera stream returns (BRB active)"
	}
	if ok, detail := s.Engine.Restart("audio -> " + mode); ok {
		return true, detail
	}
	return true, "Mode saved; stream will pick it up when (re)started"
}

func (s *Server) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	payload, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	privacy := str(payload["privacy"])
	if !truthy(payload["privacy"]) {
		privacy = r.URL.Query().Get("privacy")
	}
	privacy = strings.ToLower(privacy)
	if !youtube.ValidPrivacy(privacy) {
		sendJSON(w, obj{"error": "privacy must be one of " + strings.Join(youtube.PrivacyChoices, ", ")}, 400)
		return
	}
	fail := func(err error) {
		ye := youtube.AsError(err)
		status := 502
		if ye.Kind == "not_configured" {
			status = 501
		}
		sendJSON(w, obj{"ok": false, "kind": ye.Kind, "message": ye.Message}, status)
	}
	// "primary" (default, the 16:9 broadcast) or "vertical" (the 9:16 one)
	target := strings.ToLower(str(payload["target"]))
	if !truthy(payload["target"]) {
		target = strings.ToLower(r.URL.Query().Get("target"))
	}
	if target == "" {
		target = "primary"
	}
	if target != "primary" && target != "vertical" {
		sendJSON(w, obj{"error": "target must be primary or vertical"}, 400)
		return
	}
	if s.YouTube == nil || s.YouTube.Client == nil {
		sendJSON(w, obj{"ok": false, "kind": "not_configured", "message": "YouTube API credentials are not set."}, 501)
		return
	}
	main, vert, err := s.YouTube.PrimaryAndVertical(r.Context())
	if err != nil {
		fail(err)
		return
	}
	b := main
	if target == "vertical" {
		b = vert
	}
	if b == nil {
		msg := "No active or upcoming broadcast found on this channel."
		if target == "vertical" {
			msg = "No broadcast is bound to the vertical stream key (is the vertical stream on?)"
		}
		sendJSON(w, obj{"ok": false, "message": msg}, 409)
		return
	}
	applied, err := s.YouTube.Client.SetPrivacy(r.Context(), b.ID, privacy)
	if err != nil {
		fail(err)
		return
	}
	label := "Broadcast"
	if target == "vertical" {
		label = "Vertical broadcast"
	}
	s.log(label + " visibility set to " + applied)
	s.record("visibility", label+" visibility set to "+applied+" from the WebUI", "")
	msg := label + " visibility set to " + applied + "."
	// "Vertical follows the primary": change both at once
	if target == "primary" && vert != nil && vert.ID != b.ID && vert.Privacy != applied &&
		s.Vertical != nil && s.Vertical.FollowPrivacy() {
		if _, err := s.YouTube.Client.SetPrivacy(r.Context(), vert.ID, applied); err != nil {
			msg += " The vertical broadcast could not follow: " + youtube.AsError(err).Message
		} else {
			s.record("visibility", "Vertical broadcast visibility set to "+applied+" to match the primary", "")
			msg = "Visibility set to " + applied + " on both broadcasts."
		}
	}
	s.YouTube.Invalidate()
	sendJSON(w, obj{"ok": true, "privacy": applied, "target": target, "message": msg}, 200)
}

func (s *Server) handleSponsorSchedule(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 8192)
	if !ok {
		return
	}
	optStr := func(k string) *string {
		v, ok := p[k]
		if !ok || v == nil {
			return nil
		}
		x := str(v)
		return &x
	}
	var u sponsors.Update
	if v, ok := p["enabled"]; ok && v != nil {
		b := truthy(v)
		u.Enabled = &b
	}
	u.Start, u.End, u.Note = optStr("start"), optStr("end"), optStr("note")
	slot, mode, name := str(p["slot"]), str(p["mode"]), str(p["name"])
	entry, err := s.Sponsors.SetEntry(slot, mode, name, u)
	if err != nil {
		sendJSON(w, obj{"error": err.Error()}, 400)
		return
	}
	base := baseName(name)
	s.log(fmt.Sprintf("Sponsor schedule updated: %s/%s/%s -> %+v", slot, mode, base, entry))
	msg := "Schedule updated for " + base + ": "
	if entry.Enabled {
		msg += "enabled"
	} else {
		msg += "disabled"
	}
	if entry.Start != "" {
		msg += ", from " + entry.Start
	}
	if entry.End != "" {
		msg += ", until " + entry.End
	}
	s.record("sponsor", msg, "")
	sendJSON(w, obj{"ok": true, "entry": entry, "report": s.Sponsors.Report(30)}, 200)
}

func (s *Server) handleVerticalSave(w http.ResponseWriter, r *http.Request) {
	data := readBody(r, 8192)
	var raw map[string]any
	if data == nil || json.Unmarshal(orEmpty(data), &raw) != nil || raw == nil {
		sendJSON(w, obj{"ok": false, "message": "invalid JSON"}, 400)
		return
	}
	merged := s.Vertical.Load().AsMap()
	for k, v := range raw {
		merged[k] = v
	}
	before := s.Vertical.Load()
	saved, err := s.Vertical.Save(merged)
	if err != nil {
		sendJSON(w, obj{"ok": false, "message": fmt.Sprintf("could not save: %v", err)}, 500)
		return
	}
	if b, a := before, saved; func() bool { b.FollowPrivacy, a.FollowPrivacy = false, false; return a == b }() {
		// Only the visibility switch (YouTube > Broadcasts): nothing for the
		// encoder; the next YouTube poll applies it
		if s.YouTube != nil {
			s.YouTube.Invalidate()
		}
		msg := "Saved - the vertical broadcast's visibility is set separately."
		if saved.FollowPrivacy {
			msg = "Saved - the vertical broadcast now follows the primary's visibility."
		}
		sendJSON(w, merge(obj{"ok": true, "message": msg}, s.verticalView()), 200)
		return
	}
	if s.Relays != nil {
		if _, err := s.Relays.Render(); err != nil {
			s.log(fmt.Sprintf("Relay config refresh failed (%v)", err))
		}
	}
	state := "disabled"
	if saved.Enabled {
		state = "enabled"
	}
	s.log(fmt.Sprintf("Vertical stream settings saved (enabled=%s, %s, %dk)", pyBool(saved.Enabled), saved.Resolution, saved.BitrateKbps))
	s.record("vertical", fmt.Sprintf("Vertical 9:16 stream %s (%s, %dk)", state, saved.Resolution, saved.BitrateKbps), "info")
	msg := "Saved. Restart the stream to apply it."
	if saved.Enabled && !s.Vertical.HasKey() {
		msg = "Saved. Add the vertical stream key to start it."
	}
	if applyRequested(r.URL.Query()) {
		if s.Engine.Paused() {
			msg = "Saved - applies when you press Start."
		} else if ok, detail := s.Engine.Restart("vertical stream settings"); ok {
			what := "the 16:9 output only"
			if saved.Enabled {
				what = "both outputs"
			}
			msg = "Saved - the encoder is restarting with " + what + " (a few seconds off air)."
		} else {
			msg = "Saved, but the broadcast could not be restarted: " + detail
		}
	}
	sendJSON(w, merge(obj{"ok": true, "message": msg}, s.verticalView()), 200)
}

func (s *Server) handleLayoutSave(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 16384)
	if !ok {
		return
	}
	var overlays any = p
	if v, ok := p["overlays"]; ok {
		overlays = v
	}
	om, ok := overlays.(map[string]any)
	if !ok {
		sendJSON(w, obj{"error": "expected an 'overlays' object"}, 400)
		return
	}
	saved, err := s.Layout.SaveRaw(om)
	if err != nil {
		sendJSON(w, obj{"error": fmt.Sprintf("could not save the layout: %v", err)}, 500)
		return
	}
	// The facts box checkbox and the Lake Facts "Show on stream" switch are
	// the same setting - keep them in step whichever was used.
	fs := s.Facts.Store
	set := fs.LoadSettings()
	if set.Enabled != saved["facts"].Enabled {
		m := set.AsMap()
		m["enabled"] = saved["facts"].Enabled
		_, _ = fs.SaveSettings(m)
	}
	var parts []string
	for _, k := range layout.Slots {
		b := saved[k]
		off := ""
		if !b.Enabled {
			off = " (off)"
		}
		parts = append(parts, fmt.Sprintf("%s=%dx%d@%d,%d%s", k, b.W, b.H, b.X, b.Y, off))
	}
	s.log("Overlay layout saved: " + strings.Join(parts, ", "))
	s.preview.Stop()
	applied := false
	detail := "Saved. Restart the stream to apply it on air."
	if applyRequested(r.URL.Query()) {
		ok, msg := s.Engine.Restart("overlay layout change")
		applied = ok
		if ok {
			detail = "Saved and applied - the encoder is relaunching with the new layout (a few seconds of interruption on air)."
		} else {
			detail = "Saved, but the broadcast could not be restarted: " + msg
		}
	}
	sendJSON(w, obj{"ok": true, "applied": applied, "message": detail, "overlays": saved}, 200)
}

func (s *Server) handleFacts(w http.ResponseWriter, r *http.Request, action string) {
	fs := s.Facts.Store
	query := r.URL.Query()
	ctx := r.Context()
	switch action {
	case "settings":
		data := readBody(r, 32768)
		var raw any
		if data == nil || json.Unmarshal(orEmpty(data), &raw) != nil {
			sendJSON(w, obj{"error": "invalid JSON"}, 400)
			return
		}
		rm, ok := raw.(map[string]any)
		if !ok {
			sendJSON(w, obj{"error": "expected an object"}, 400)
			return
		}
		before := fs.LoadSettings()
		m := before.AsMap()
		for k, v := range rm {
			m[k] = v
		}
		saved, err := fs.SaveSettings(m)
		if err != nil {
			sendJSON(w, obj{"error": fmt.Sprintf("could not save: %v", err)}, 500)
			return
		}
		msg := "Saved."
		l := s.Layout.Load()
		if l["facts"].Enabled != saved.Enabled {
			b := l["facts"]
			b.Enabled = saved.Enabled
			l["facts"] = b
			_, _ = s.Layout.Save(l)
			s.preview.Stop()
			msg = "Saved. Restart the stream to add or remove the card on air."
			if applyRequested(query) {
				onoff, act := "off", "remove"
				if saved.Enabled {
					onoff, act = "on", "add"
				}
				if ok, detail := s.Engine.Restart("lake facts switched " + onoff); ok {
					msg = "Saved - the encoder is restarting to " + act + " the card (a few seconds of interruption on air)."
				} else {
					msg = "Saved, but the broadcast could not be restarted: " + detail
				}
			}
		}
		if lakefacts.Norm(before.LakeName) != lakefacts.Norm(saved.LakeName) && saved.LakeName != "" {
			msg += " New lake: a fresh library will be built for it."
		}
		s.log(fmt.Sprintf("Lake Facts settings saved (enabled=%s, model=%s, daily cap $%v, total cap $%v)",
			pyBool(saved.Enabled), saved.ModelID(), saved.DailyLimitUSD, saved.TotalLimitUSD))
		sendJSON(w, merge(obj{"ok": true, "message": msg}, s.Facts.View(ctx)), 200)
	case "generate":
		go func() {
			set := fs.LoadSettings()
			call := s.Facts.Gemini.Caller(set)
			if s.Facts.Call != nil {
				call = s.Facts.Call(set)
			}
			res := fs.Generate(s.ctx, set, true, call, time.Now())
			s.log("Lake Facts manual batch: " + res.Message)
		}()
		sendJSON(w, obj{"ok": true, "message": "Generating a batch - this takes a minute or two."}, 200)
	case "test":
		set := fs.LoadSettings()
		call := s.Facts.Gemini.Caller(set)
		if s.Facts.Call != nil {
			call = s.Facts.Call(set)
		}
		res := fs.TestKey(ctx, set, call)
		s.log("Lake Facts key test: " + res.Message)
		sendJSON(w, res, 200)
	case "next":
		_ = fs.RequestNext()
		sendJSON(w, obj{"ok": true, "message": "Skipping to the next card."}, 200)
	case "delete":
		ok := fs.DeleteItem(query.Get("id"))
		msg, status := "Deleted - it won't come back.", 200
		if !ok {
			msg, status = "Not found.", 404
		}
		sendJSON(w, obj{"ok": ok, "message": msg}, status)
	case "clear":
		fs.ClearBank()
		s.log("Lake Facts library cleared from the WebUI")
		sendJSON(w, obj{"ok": true, "message": "Library cleared - it will be rebuilt."}, 200)
	case "leaderboard-reset":
		fs.ResetLeaderboard()
		s.log("Lake Facts leaderboard reset from the WebUI")
		sendJSON(w, obj{"ok": true, "message": "Leaderboard reset."}, 200)
	case "player-hide":
		h := q(query, "hidden", "1")
		hidden := h != "0" && h != "false"
		ok := fs.SetHidden(query.Get("id"), hidden)
		msg, status := "Back on the leaderboard.", 200
		if hidden {
			msg = "Hidden from the leaderboard and chat."
		}
		if !ok {
			msg, status = "Not found.", 404
		}
		sendJSON(w, obj{"ok": ok, "message": msg}, status)
	case "reset-total":
		fs.ResetTotal()
		sendJSON(w, obj{"ok": true, "message": "Lifetime spend counter reset."}, 200)
	default:
		sendJSON(w, obj{"error": "unknown action"}, 404)
	}
}

// ---------------------------------------------------------------- scenes

func (s *Server) handleTake(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	target := s.Scenes.Resolve(str(p["target"]))
	ok, msg, v := s.Scenes.Take(target)
	if !ok {
		sendJSON(w, obj{"error": msg}, 400)
		return
	}
	s.log(fmt.Sprintf("Program take: %s (%s)", v.Program, v.ProgramName))
	level := "warn"
	if v.Program == "live" {
		level = "info"
	}
	s.record("program", "On air: "+v.ProgramName, level)
	sendJSON(w, merge(obj{"ok": true, "message": msg}, s.scenePayload()), 200)
}

func (s *Server) handleSetPreview(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	target := ""
	if truthy(p["target"]) {
		target = strings.ToLower(strings.TrimSpace(str(p["target"])))
	}
	ok, msg, _ := s.Scenes.SetPreview(target)
	if !ok {
		sendJSON(w, obj{"error": msg}, 400)
		return
	}
	sendJSON(w, merge(obj{"ok": true, "message": msg}, s.scenePayload()), 200)
}

func sceneID(p obj) string {
	v, ok := p["id"]
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(str(v)))
}

func (s *Server) handleSceneSave(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 65536)
	if !ok {
		return
	}
	id := sceneID(p)
	raw := p
	if sc, ok := p["scene"].(map[string]any); ok && len(sc) > 0 {
		raw = sc
	}
	saved, err := s.Scenes.Save(id, raw)
	if err != nil {
		if strings.HasPrefix(err.Error(), "scene id") {
			sendJSON(w, obj{"error": err.Error()}, 400)
		} else {
			sendJSON(w, obj{"error": "could not save scene: " + err.Error()}, 500)
		}
		return
	}
	s.log(fmt.Sprintf("Scene saved: %s (%s)", id, saved.Name))
	sendJSON(w, merge(obj{"ok": true, "message": fmt.Sprintf("Saved '%s'.", saved.Name)}, s.scenePayload()), 200)
}

func (s *Server) handleSceneDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	id := sceneID(p)
	if err := s.Scenes.Delete(id); err != nil {
		if errors.Is(err, scenes.ErrUnknown) {
			sendJSON(w, obj{"error": "unknown scene"}, 404)
		} else {
			sendJSON(w, obj{"error": err.Error()}, 400)
		}
		return
	}
	s.log("Scene deleted: " + id)
	sendJSON(w, merge(obj{"ok": true, "message": "Scene deleted."}, s.scenePayload()), 200)
}

func (s *Server) handleSceneNominate(w http.ResponseWriter, r *http.Request, fallback bool) {
	p, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	id := sceneID(p)
	set, msg, logMsg := s.Scenes.SetAway, "Away card updated - this is what the switch takes to air.", "Away scene set to "
	if fallback {
		set, msg, logMsg = s.Scenes.SetFallback, "Automatic camera-failure card updated.", "Automatic fallback scene set to "
	}
	if err := set(id); err != nil {
		if errors.Is(err, scenes.ErrUnknown) {
			sendJSON(w, obj{"error": "unknown scene"}, 404)
		} else {
			sendJSON(w, obj{"error": err.Error()}, 500)
		}
		return
	}
	s.log(logMsg + id)
	sendJSON(w, merge(obj{"ok": true, "message": msg}, s.scenePayload()), 200)
}

// upload reads a multipart form's "file" part; it answers the error itself.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) (fields map[string]string, filename string, data []byte, ok bool) {
	if !strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") {
		sendJSON(w, obj{"error": "expected multipart/form-data"}, 400)
		return nil, "", nil, false
	}
	tooBig := func() {
		sendJSON(w, obj{"error": fmt.Sprintf("upload too large (max %dMB)", MaxUpload/(1024*1024))}, 413)
	}
	if r.ContentLength > MaxUpload {
		tooBig()
		return nil, "", nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxUpload)
	if err := r.ParseMultipartForm(MaxUpload); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			tooBig()
		} else {
			sendJSON(w, obj{"error": "no file provided"}, 400)
		}
		return nil, "", nil, false
	}
	fields = map[string]string{}
	for k, v := range r.MultipartForm.Value {
		if len(v) > 0 {
			fields[k] = v[0]
		}
	}
	fh := r.MultipartForm.File["file"]
	if len(fh) == 0 {
		sendJSON(w, obj{"error": "no file provided"}, 400)
		return nil, "", nil, false
	}
	f, err := fh[0].Open()
	if err != nil {
		sendJSON(w, obj{"error": "no file provided"}, 400)
		return nil, "", nil, false
	}
	defer f.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		sendJSON(w, obj{"error": "no file provided"}, 400)
		return nil, "", nil, false
	}
	return fields, fh[0].Filename, buf.Bytes(), true
}

func writeAtomically(path string, data []byte) error {
	tmp := path + ".uploading"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, path)
}

func (s *Server) handleSceneBackground(w http.ResponseWriter, r *http.Request) {
	_, filename, data, ok := s.upload(w, r)
	if !ok {
		return
	}
	p := s.Scenes.BackgroundPath(filename)
	if p == "" {
		sendJSON(w, obj{"error": "invalid filename (png, jpg, jpeg, webp only)"}, 400)
		return
	}
	if len(data) == 0 || !validImage(data) {
		sendJSON(w, obj{"error": "file does not look like a valid image"}, 400)
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := writeAtomically(p, data); err != nil {
		sendJSON(w, obj{"error": fmt.Sprintf("could not save: %v", err)}, 500)
		return
	}
	name := filepath.Base(p)
	s.log(fmt.Sprintf("Scene background uploaded: %s (%d bytes)", name, len(data)))
	for id, sc := range s.Scenes.Load().Scenes {
		if sc.Background == name {
			_, _ = s.Scenes.Save(id, sc.AsMap())
		}
	}
	sendJSON(w, merge(obj{"ok": true, "message": "uploaded " + name, "background": name}, s.scenePayload()), 200)
}

func (s *Server) handleAdUpload(w http.ResponseWriter, r *http.Request) {
	fields, filename, data, ok := s.upload(w, r)
	if !ok {
		return
	}
	slot, mode := fields["slot"], fields["mode"]
	p := s.safeAdPath(slot, mode, filename)
	if p == "" {
		sendJSON(w, obj{"error": "invalid slot/mode/filename (png, jpg, jpeg, webp only; simple names only)"}, 400)
		return
	}
	if len(data) == 0 || !validImage(data) {
		sendJSON(w, obj{"error": "file does not look like a valid image"}, 400)
		return
	}
	if err := writeAtomically(p, data); err != nil {
		sendJSON(w, obj{"error": fmt.Sprintf("could not save: %v", err)}, 500)
		return
	}
	s.log(fmt.Sprintf("Ad uploaded: %s/%s/%s (%d bytes)", slot, mode, filepath.Base(p), len(data)))
	sendJSON(w, obj{"ok": true, "message": "uploaded " + filepath.Base(p), "ads": s.listAds()}, 200)
}

func (s *Server) handleAdDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 4096)
	if !ok {
		return
	}
	slot, mode := str(p["slot"]), str(p["mode"])
	path := s.safeAdPath(slot, mode, str(p["name"]))
	if path == "" || !exists(path) {
		sendJSON(w, obj{"error": "file not found"}, 404)
		return
	}
	if err := os.Remove(path); err != nil {
		sendJSON(w, obj{"error": err.Error()}, 500)
		return
	}
	s.Sponsors.Forget(slot, mode, filepath.Base(path))
	s.log("Ad deleted: " + path)
	sendJSON(w, obj{"ok": true, "message": "deleted " + filepath.Base(path), "ads": s.listAds()}, 200)
}

// ---------------------------------------------------------------- automation

func (s *Server) handleRulesSave(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 65536)
	if !ok {
		return
	}
	rules, isList := p["rules"].([]any)
	if _, present := p["rules"]; present && p["rules"] != nil && !isList {
		sendJSON(w, obj{"error": "'rules' must be a list"}, 400)
		return
	}
	enabled, present := p["enabled"]
	if !present {
		enabled = false
	}
	saved, err := s.Presence.SaveRaw(map[string]any{"enabled": enabled, "rules": nonNil(rules)})
	if err != nil {
		sendJSON(w, obj{"error": fmt.Sprintf("could not save rules: %v", err)}, 500)
		return
	}
	// Apply now, so switching the master toggle off releases an engaged rule.
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				s.log(fmt.Sprintf("presence tick after save failed: %v", rec))
			}
		}()
		s.Presence.Tick()
	}()
	kept := len(saved.Rules)
	state := "disabled"
	if saved.Enabled {
		state = "enabled"
	}
	s.log(fmt.Sprintf("Presence rules saved: %s, %d rule(s)", state, kept))
	msg := "Presence rules saved. They are switched off, so nothing will change on its own."
	if saved.Enabled {
		plural := "s"
		if kept == 1 {
			plural = ""
		}
		msg = fmt.Sprintf("Presence rules saved and active (%d rule%s).", kept, plural)
	}
	sendJSON(w, merge(obj{"ok": true, "message": msg, "dropped": max(0, len(rules)-kept)}, s.haPayload()), 200)
}

func (s *Server) handleScheduleSave(w http.ResponseWriter, r *http.Request) {
	p, ok := jsonBody(w, r, 65536)
	if !ok {
		return
	}
	rules, isList := p["rules"].([]any)
	if _, present := p["rules"]; present && p["rules"] != nil && !isList {
		sendJSON(w, obj{"error": "'rules' must be a list"}, 400)
		return
	}
	get := func(k string, def any) any {
		if v, ok := p[k]; ok {
			return v
		}
		return def
	}
	saved, err := s.Schedule.SaveRaw(map[string]any{
		"enabled":        get("enabled", false),
		"apply_on_start": get("apply_on_start", true),
		"rules":          nonNil(rules),
		// Enabling must not instantly fire every rule that passed today.
		"last_tick": float64(s.now().UnixNano()) / 1e9,
	})
	if err != nil {
		sendJSON(w, obj{"error": fmt.Sprintf("could not save schedule: %v", err)}, 500)
		return
	}
	state := "disabled"
	msg := "Schedule saved. It is switched off, so nothing will change on its own."
	if saved.Enabled {
		state, msg = "enabled", "Schedule saved and running."
	}
	s.log(fmt.Sprintf("Schedule saved: %s, %d rule(s)", state, len(saved.Rules)))
	sendJSON(w, merge(obj{"ok": true, "message": msg}, s.Schedule.Status(r.Context())), 200)
}
