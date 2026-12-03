package admin

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // overlay and scene PNGs
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // scene backgrounds and sponsor uploads

	"github.com/McGeaverBeaver/VantageCamLive/internal/atomicfile"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/pipeline"
)

// ---------------------------------------------------------------- preview FFmpeg

// Preview is the on-demand FFmpeg that mirrors the broadcast composition into
// low-fps MJPEG frames. It runs only while someone watches and stops itself
// after the idle timeout.
type Preview struct {
	s          *Server
	mu         sync.Mutex
	cmd        *exec.Cmd
	done       chan struct{}
	source     string
	mode       string
	startedAt  time.Time
	lastAccess time.Time
	viewers    int
	lastError  string
}

func newPreview(s *Server) *Preview {
	return &Preview{s: s, source: "auto", mode: "auto"}
}

func (p *Preview) jpg() string    { return filepath.Join(p.s.PreviewTo, "preview.jpg") }
func (p *Preview) camJPG() string { return filepath.Join(p.s.PreviewTo, "preview_camera.jpg") }

func (p *Preview) fps() int {
	if p.s.Cfg.PreviewLowCPU {
		return 1
	}
	return p.s.Cfg.PreviewFPS
}

func (p *Preview) running() bool {
	if p.cmd == nil || p.done == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *Preview) cameraURL() string {
	if p.s.Relays != nil {
		return p.s.Relays.CameraInputURL()
	}
	return p.s.secret("rtsp_source")
}

// Args builds the preview command line (without the binary).
func (p *Preview) Args(source string, sceneLayer bool) []string {
	s := p.s
	cw, ch := layout.CanvasW, layout.CanvasH
	fps := p.fps()
	l := s.Layout.Load()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	var base string
	if source == "brb" {
		// -re: read the looped image at realtime rate, otherwise FFmpeg
		// encodes as fast as it can and burns a full core
		args = append(args, "-re", "-loop", "1", "-framerate", strconv.Itoa(fps), "-i", s.p("fallback.png"))
		base = fmt.Sprintf("[0:v]scale=%d:%d,format=yuv420p[base]", cw, ch)
	} else {
		if s.Cfg.PreviewLowCPU {
			args = append(args, "-skip_frame", "nokey")
		}
		args = append(args, pipeline.InputQueue(512)...)
		args = append(args, "-rtsp_transport", "tcp",
			"-buffer_size", "1048576", "-max_delay", "500000",
			"-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err",
			"-timeout", "3000000", "-i", p.cameraURL())
		if s.Cfg.ScalingMode == "fill" {
			base = fmt.Sprintf("[0:v]fps=%d,scale=%d:%d:force_original_aspect_ratio=increase:flags=bilinear,crop=%d:%d,format=yuv420p[base]",
				fps, cw, ch, cw, ch)
		} else {
			base = fmt.Sprintf("[0:v]fps=%d,scale=%d:%d:force_original_aspect_ratio=decrease:flags=bilinear,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,format=yuv420p[base]",
				fps, cw, ch, cw, ch)
		}
	}
	type ov struct{ list, scale, coords string }
	var ovs []ov
	// The scene layer leads, as in the broadcast. "auto" mirrors what airs,
	// so it carries the layer; an explicit "camera" pick must not, or a card
	// on air would hide the camera the operator wants to check.
	if sceneLayer && exists(s.p("scene_layer.txt")) {
		ovs = append(ovs, ov{s.p("scene_layer.txt"), fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", cw, ch), "0:0"})
	}
	lists := map[string]string{"tl": "ad_playlist_tl.txt", "tr": "ad_playlist_tr.txt",
		"weather": "weather_list.txt", "facts": "facts_list.txt"}
	for _, slot := range []string{"tl", "tr", "weather", "facts"} {
		if slot == "weather" && !s.Cfg.WeatherEnabled {
			continue
		}
		if slot == "facts" && !exists(s.p(lists[slot])) {
			continue
		}
		b := l[slot]
		if !b.Enabled {
			continue
		}
		ovs = append(ovs, ov{s.p(lists[slot]), fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", b.W, b.H),
			fmt.Sprintf("%d:%d", b.X, b.Y)})
	}
	chain, last := base, "base"
	tap := source != "brb"
	if tap {
		// One decode, two JPEGs: a clean camera frame for the Preview bus.
		chain += fmt.Sprintf(";[base]split=2[bmain][bsnap];[bsnap]scale=%d:-2[camout]", s.Cfg.PreviewWidth)
		last = "bmain"
	}
	for i, o := range ovs {
		idx := i + 1
		args = append(args, "-f", "concat", "-safe", "0", "-stream_loop", "-1", "-i", o.list)
		chain += fmt.Sprintf(";[%d:v]%s,format=rgba[ovr%d];[%s][ovr%d]overlay=%s:eof_action=pass:shortest=0[v%d]",
			idx, o.scale, idx, last, idx, o.coords, idx)
		last = fmt.Sprintf("v%d", idx)
	}
	chain += fmt.Sprintf(";[%s]scale=%d:-2[vout]", last, s.Cfg.PreviewWidth)
	args = append(args, "-filter_complex", chain, "-map", "[vout]", "-an",
		"-q:v", strconv.Itoa(s.Cfg.PreviewQuality),
		"-f", "image2", "-update", "1", "-atomic_writing", "1", p.jpg())
	if tap {
		args = append(args, "-map", "[camout]", "-an", "-r", "1", "-q:v", "5",
			"-f", "image2", "-update", "1", "-atomic_writing", "1", p.camJPG())
	}
	return args
}

func (p *Preview) resolve(mode string) string {
	if mode == "camera" || mode == "brb" {
		return mode
	}
	if readText(p.s.p("stream_mode"), "") == "fallback" && exists(p.s.p("fallback.png")) {
		return "brb"
	}
	return "camera"
}

// Start runs the preview for source auto, camera or brb.
func (p *Preview) Start(requested string) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mode := requested
	if mode != "auto" && mode != "camera" && mode != "brb" {
		mode = "auto"
	}
	source := p.resolve(mode)
	layer := mode == "auto"
	if p.running() {
		if source == p.source && mode == p.mode {
			p.lastAccess = time.Now()
			return true, "already running"
		}
		p.stopLocked()
	}
	if source == "camera" && p.s.secret("rtsp_source") == "" {
		return false, "no camera URL is configured"
	}
	_ = os.MkdirAll(p.s.PreviewTo, 0o755)
	_ = os.Remove(p.jpg())
	args := p.Args(source, layer)
	p.s.log(fmt.Sprintf("Starting preview ffmpeg (mode=%s, source=%s, scene_layer=%s, fps=%d, width=%d)",
		mode, source, pyBool(layer), p.fps(), p.s.Cfg.PreviewWidth))
	cmd := exec.Command(p.s.Cfg.FFmpeg, args...)
	ownGroup(cmd)
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		p.lastError = fmt.Sprintf("failed to launch ffmpeg: %v", err)
		return false, p.lastError
	}
	done := make(chan struct{})
	p.cmd, p.done = cmd, done
	p.source, p.mode = source, mode
	p.startedAt, p.lastAccess, p.lastError = time.Now(), time.Now(), ""
	go func() {
		data, _ := io.ReadAll(stderr)
		_ = cmd.Wait()
		close(done)
		if text := strings.TrimSpace(strings.ToValidUTF8(string(data), "�")); text != "" {
			lines := splitLines(text)
			if len(lines) > 5 {
				lines = lines[len(lines)-5:]
			}
			msg := strings.Join(lines, " | ")
			if len(msg) > 500 {
				msg = msg[len(msg)-500:]
			}
			p.mu.Lock()
			if p.cmd == cmd || p.lastError == "" {
				p.lastError = msg
			}
			p.mu.Unlock()
			p.s.log("preview ffmpeg stderr: " + msg)
		}
	}()
	return true, fmt.Sprintf("preview started (source=%s)", source)
}

func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func (p *Preview) stopLocked() {
	cmd, done := p.cmd, p.done
	p.cmd, p.done = nil, nil
	p.startedAt = time.Time{}
	if cmd != nil && done != nil {
		select {
		case <-done:
		default:
			signalGroup(cmd, false)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				signalGroup(cmd, true)
				select {
				case <-done:
				case <-time.After(2 * time.Second):
				}
			}
		}
	}
	_ = os.Remove(p.jpg())
}

// Stop ends the preview; it reports whether one was running.
func (p *Preview) Stop() bool {
	p.mu.Lock()
	was := p.running()
	p.stopLocked()
	p.mu.Unlock()
	if was {
		p.s.log("Preview stopped")
	}
	return was
}

func (p *Preview) touch() {
	p.mu.Lock()
	p.lastAccess = time.Now()
	p.mu.Unlock()
}

func (p *Preview) reaper(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.mu.Lock()
		if p.cmd != nil {
			if !p.running() {
				code := -1
				if p.cmd.ProcessState != nil {
					code = p.cmd.ProcessState.ExitCode()
				}
				p.s.log(fmt.Sprintf("Preview ffmpeg exited (code %d)", code))
				p.cmd, p.done, p.startedAt = nil, nil, time.Time{}
			} else if idle := time.Since(p.lastAccess); p.viewers <= 0 && idle > p.s.Cfg.PreviewIdle {
				p.s.log(fmt.Sprintf("Preview idle for %ds - stopping to save CPU", int(idle.Seconds())))
				p.stopLocked()
			}
		}
		p.mu.Unlock()
	}
}

// Status is the preview's state for the page.
func (p *Preview) Status() obj {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.running()
	var pid, source, mode any
	uptime := 0
	if run {
		pid, source, mode = p.cmd.Process.Pid, p.source, p.mode
		if !p.startedAt.IsZero() {
			uptime = int(time.Since(p.startedAt).Seconds())
		}
	}
	var age any
	has := false
	if fi, err := os.Stat(p.jpg()); err == nil {
		has, age = true, round(time.Since(fi.ModTime()).Seconds(), 1)
	}
	return obj{
		"running":              run,
		"pid":                  pid,
		"source":               source,
		"mode":                 mode,
		"viewers":              p.viewers,
		"uptime_seconds":       uptime,
		"has_frame":            has,
		"frame_age_seconds":    age,
		"idle_timeout_seconds": int(p.s.Cfg.PreviewIdle.Seconds()),
		"fps":                  p.fps(),
		"width":                p.s.Cfg.PreviewWidth,
		"low_cpu_mode":         p.s.Cfg.PreviewLowCPU,
		"last_error":           p.lastError,
	}
}

func (p *Preview) addViewer(d int) {
	p.mu.Lock()
	p.viewers = max(0, p.viewers+d)
	p.mu.Unlock()
}

// ---------------------------------------------------------------- camera still

// snapshotter grabs one JPEG from the camera, cached briefly, preferring the
// running preview's own camera tap so no second RTSP session is opened.
type snapshotter struct {
	s        *Server
	mu       sync.Mutex
	at       time.Time
	failedAt time.Time
	err      string
}

const (
	snapshotTTL      = 10 * time.Second
	snapshotCooldown = 30 * time.Second
	previewTapMaxAge = 20 * time.Second
)

var rtspCredsRE = regexp.MustCompile(`//[^/@\s]*:[^/@\s]*@`)

func maskRTSP(t string) string { return rtspCredsRE.ReplaceAllString(t, "//***:***@") }

func (sn *snapshotter) lastError() string {
	sn.mu.Lock()
	defer sn.mu.Unlock()
	return sn.err
}

func (sn *snapshotter) path() string { return sn.s.p("camera_snapshot.jpg") }

// grab returns the path of a recent camera frame, or "" (lastError says why).
func (sn *snapshotter) grab(ctx context.Context, force bool) string {
	sn.mu.Lock()
	defer sn.mu.Unlock()
	s := sn.s
	if fi, err := os.Stat(s.preview.camJPG()); err == nil && time.Since(fi.ModTime()) < previewTapMaxAge {
		sn.err = ""
		return s.preview.camJPG()
	}
	path := sn.path()
	have := exists(path)
	if !force && !sn.at.IsZero() && time.Since(sn.at) < snapshotTTL && have {
		return path
	}
	if s.secret("rtsp_source") == "" {
		sn.err = "no camera URL is configured"
		return ""
	}
	orLast := func() string {
		if exists(path) {
			return path
		}
		return ""
	}
	if !force && !sn.failedAt.IsZero() && time.Since(sn.failedAt) < snapshotCooldown {
		return orLast()
	}
	tmp := path + ".tmp"
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	snapArgs := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	snapArgs = append(snapArgs, pipeline.InputQueue(512)...)
	snapArgs = append(snapArgs, "-rtsp_transport", "tcp", "-buffer_size", "4194304",
		"-max_delay", "500000", "-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err",
		"-timeout", "8000000", "-i", s.preview.cameraURL(),
		"-frames:v", "1", "-q:v", "4", "-an", "-f", "mjpeg", tmp)
	cmd := exec.CommandContext(cctx, s.Cfg.FFmpeg, snapArgs...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		sn.failedAt, sn.err = time.Now(), "the camera did not deliver a frame within 25s"
		return orLast()
	}
	if err != nil && cmd.ProcessState == nil {
		sn.failedAt, sn.err = time.Now(), fmt.Sprintf("could not run ffmpeg: %v", err)
		return orLast()
	}
	if err == nil && exists(tmp) {
		if atomicfile.Replace(tmp, path) == nil {
			sn.at, sn.failedAt, sn.err = time.Now(), time.Time{}, ""
			return path
		}
	}
	msg := strings.TrimSpace(stderr.String())
	last := fmt.Sprintf("ffmpeg exited %d", cmd.ProcessState.ExitCode())
	if msg != "" {
		lines := splitLines(msg)
		last = maskRTSP(lines[len(lines)-1])
	}
	if len(last) > 200 {
		last = last[:200]
	}
	sn.failedAt, sn.err = time.Now(), last
	s.log("Camera snapshot failed: " + last)
	_ = os.Remove(tmp)
	return orLast()
}

// ---------------------------------------------------------------- bus stills

func decodeFile(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

func scaled(src image.Image, w, h int, k draw.Interpolator) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, max(1, w), max(1, h)))
	k.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

// composeStill renders what a bus would show as JPEG bytes, from the same
// overlay PNGs and layout the encoder uses (no second FFmpeg).
func (s *Server) composeStill(ctx context.Context, target string) ([]byte, string) {
	cw, ch := layout.CanvasW, layout.CanvasH
	l := s.Layout.Load()
	base := image.NewRGBA(image.Rect(0, 0, cw, ch))
	if target == "live" {
		snap := s.snap.grab(ctx, false)
		if snap == "" {
			if e := s.snap.lastError(); e != "" {
				return nil, e
			}
			return nil, "camera snapshot unavailable"
		}
		cam, err := decodeFile(snap)
		if err != nil {
			return nil, "camera snapshot unreadable"
		}
		b := cam.Bounds()
		iw, ih := float64(b.Dx()), float64(b.Dy())
		if s.Cfg.ScalingMode == "fill" {
			sc := max(float64(cw)/iw, float64(ch)/ih)
			r := scaled(cam, int(iw*sc), int(ih*sc), draw.BiLinear)
			left, top := (r.Bounds().Dx()-cw)/2, (r.Bounds().Dy()-ch)/2
			draw.Draw(base, base.Bounds(), r, image.Pt(left, top), draw.Src)
		} else {
			sc := min(float64(cw)/iw, float64(ch)/ih)
			r := scaled(cam, int(iw*sc), int(ih*sc), draw.BiLinear)
			draw.Draw(base, base.Bounds(), image.NewUniform(color.Black), image.Point{}, draw.Src)
			off := image.Pt((cw-r.Bounds().Dx())/2, (ch-r.Bounds().Dy())/2)
			draw.Draw(base, r.Bounds().Add(off), r, image.Point{}, draw.Src)
		}
	} else {
		card := s.Scenes.ScenePNG(target)
		if !exists(card) {
			if err := s.Scenes.RenderScene(target); err != nil {
				return nil, fmt.Sprintf("scene '%s' could not be rendered", target)
			}
		}
		img, err := decodeFile(card)
		if err != nil {
			return nil, "scene card unreadable"
		}
		draw.BiLinear.Scale(base, base.Bounds(), img, img.Bounds(), draw.Src, nil)
	}
	for _, o := range []struct{ slot, file string }{
		{"tl", "current_ad_tl.png"}, {"tr", "current_ad_tr.png"}, {"weather", "weather_combined.png"},
	} {
		if o.slot == "weather" && !s.Cfg.WeatherEnabled {
			continue
		}
		box := l[o.slot]
		if !box.Enabled || !exists(s.p(o.file)) {
			continue
		}
		ov, err := decodeFile(s.p(o.file))
		if err != nil {
			continue
		}
		b := ov.Bounds()
		ratio := min(float64(box.W)/float64(b.Dx()), float64(box.H)/float64(b.Dy()))
		if ratio <= 0 {
			continue
		}
		r := scaled(ov, int(float64(b.Dx())*ratio), int(float64(b.Dy())*ratio), draw.CatmullRom)
		draw.Draw(base, r.Bounds().Add(image.Pt(box.X, box.Y)), r, image.Point{}, draw.Over)
	}
	w := s.Cfg.PreviewWidth
	h := max(1, int(float64(w)*float64(ch)/float64(cw)+0.5))
	out := scaled(base, w, h, draw.CatmullRom)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 82}); err != nil {
		return nil, "could not encode the still"
	}
	return buf.Bytes(), "ok"
}

// validImage is a best-effort check that an upload really is an image.
func validImage(data []byte) bool {
	_, _, err := image.Decode(bytes.NewReader(data))
	return err == nil
}
