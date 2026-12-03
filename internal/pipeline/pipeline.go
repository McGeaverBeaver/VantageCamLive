package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

// Canvas is the composition size overlays are positioned in.
const (
	CanvasW = 2560
	CanvasH = 1440
)

// rtspInputTail are the camera input options, tuned for reliability over
// latency: TCP (retransmits), a 4 MB receive buffer, 500 ms reassembly,
// generated timestamps, corrupt frames dropped, decode errors ignored and a
// 3 s timeout so failures are noticed quickly. The input is always the
// loopback camera relay, never the camera URL itself.
var rtspInputTail = []string{
	"-rtsp_transport", "tcp", "-buffer_size", "4194304",
	"-max_delay", "500000", "-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err", "-timeout", "3000000",
}

// inputQueue says whether this FFmpeg takes -thread_queue_size on an input.
// FFmpeg 9 made it an output-only option and refuses to start when it is
// given for an input ("Error opening input files: Invalid argument"), so the
// engine checks once at start (DetectInputQueue) and leaves it out there.
var inputQueue atomic.Bool

func init() { inputQueue.Store(true) }

// SetInputQueue records whether -thread_queue_size may precede an input.
func SetInputQueue(ok bool) { inputQueue.Store(ok) }

// InputQueue returns the deep-input-queue option for an input, or nothing
// when this FFmpeg does not take it there.
func InputQueue(packets int) []string {
	if !inputQueue.Load() {
		return nil
	}
	return []string{"-thread_queue_size", strconv.Itoa(packets)}
}

// RTSPInput is the full option list that goes before the camera's -i.
func RTSPInput() []string {
	return append(InputQueue(2048), rtspInputTail...)
}

// InputQueueProbeArgs is a one-frame run that only fails with a message
// naming thread_queue_size when the option is not an input option.
func InputQueueProbeArgs() []string {
	return []string{"-hide_banner", "-v", "error", "-nostdin", "-thread_queue_size", "8",
		"-f", "lavfi", "-i", "nullsrc=s=16x16:r=1", "-frames:v", "1", "-f", "null", "-"}
}

// InputQueueRejected reads that probe's output.
func InputQueueRejected(output string) bool {
	return strings.Contains(output, "thread_queue_size") && strings.Contains(output, "cannot be applied to input")
}

// Settings are the encoder settings for one launch.
type Settings struct {
	Backend   Backend
	Composite Composite
	GOOS      string // "" = CurrentOS

	VAAPIDevice string // /dev/dri/renderD128
	ScalingMode string // fill | fit
	CamW, CamH  int    // camera size, 0 when unknown

	OutW, OutH      int // YouTube output size
	BitrateK        int // YouTube bitrate cap in kbps
	Quality         int // quality target (QVBR / CQ), lower is sharper
	VAAPIQVBR       bool
	SoftwarePreset  string
	SoftwareCRF     int
	KeyframeSeconds int

	// Local preview leg (ENABLE_LOCAL_STREAM)
	LocalBitrate string // VIDEO_BITRATE, e.g. 14M
	LocalFPS     int
}

func (s Settings) goos() string {
	if s.GOOS != "" {
		return s.GOOS
	}
	return CurrentOS
}

func (s Settings) fill() bool { return s.ScalingMode == "fill" }

// Overlay is one looping image playlist drawn on the canvas.
type Overlay struct {
	List       string // concat playlist file
	X, Y, W, H int
}

// Audio modes.
const (
	AudioMuted   = "muted"
	AudioUnmuted = "unmuted"
	AudioMusic   = "music"
)

// Output is where the encode goes.
type Output struct {
	Format string   // flv | tee | rtsp
	Target string   // URL or tee spec
	Extra  []string // e.g. -flags +global_header for tee
}

// BuildOutput is the YouTube output, plus a tee fan-out when there are
// simulcast targets. Every tee leg carries onfail=ignore so a dead
// Facebook/Twitch endpoint can never take YouTube down with it. Targets are
// loopback relay URLs, never the real ingest URL and key.
func BuildOutput(youtube string, simulcast []string) Output {
	if len(simulcast) == 0 {
		return Output{Format: "flv", Target: youtube}
	}
	var legs []string
	if youtube != "" {
		legs = append(legs, "[f=flv:onfail=ignore]"+youtube)
	}
	for _, u := range simulcast {
		if u != "" {
			legs = append(legs, "[f=flv:onfail=ignore]"+u)
		}
	}
	return Output{Format: "tee", Target: strings.Join(legs, "|"), Extra: []string{"-flags", "+global_header"}}
}

// Job is one encoder launch.
type Job struct {
	Settings Settings
	Camera   string    // camera input URL (loopback relay)
	Overlays []Overlay // in drawing order, scene layer first
	Audio    string    // muted | unmuted | music
	Music    string    // concat playlist for music mode
	Output   Output
}

// hwInit initialises the backend's device for filters and the encoder.
func hwInit(s Settings) []string {
	switch s.Backend {
	case VAAPI:
		return []string{"-init_hw_device", "vaapi=va:" + s.VAAPIDevice, "-filter_hw_device", "va"}
	case QSV:
		if s.goos() == "windows" {
			// Direct3D 11 works without a desktop (inside a Windows service);
			// the older DXVA2 default does not.
			return []string{"-init_hw_device", "d3d11va=dx", "-init_hw_device", "qsv=qs@dx", "-filter_hw_device", "qs"}
		}
		return []string{"-init_hw_device", "vaapi=va:" + s.VAAPIDevice, "-init_hw_device", "qsv=qs@va", "-filter_hw_device", "qs"}
	case NVENC:
		return []string{"-init_hw_device", "cuda=cu", "-filter_hw_device", "cu"}
	}
	return nil
}

// hwDecodeArgs go before the camera's -i when decoding on the GPU.
func hwDecodeArgs(s Settings) []string {
	switch s.Backend {
	case VAAPI:
		return []string{"-hwaccel", "vaapi", "-hwaccel_device", "va", "-hwaccel_output_format", "vaapi"}
	case NVENC:
		return []string{"-hwaccel", "cuda", "-hwaccel_device", "cu", "-hwaccel_output_format", "cuda"}
	case QSV:
		return []string{"-hwaccel", "qsv", "-hwaccel_device", "qs", "-hwaccel_output_format", "qsv"}
	case AMF:
		// Decode on the GPU, frames come back to system memory by themselves
		return []string{"-hwaccel", "d3d11va"}
	}
	return nil
}

// fitSize returns the scaled camera size for the canvas (even numbers).
func fitSize(camW, camH int, fill bool) (int, int) {
	cw, ch := CanvasW, CanvasH
	wider := camW*ch >= camH*cw
	if fill == wider {
		// fill + wider camera, or fit + taller camera: height decides
		return (camW * ch / camH) / 2 * 2, ch
	}
	return cw, (camH * cw / camW) / 2 * 2
}

// cpuPlace is the CPU crop (fill) or pad (fit) to the canvas.
func cpuPlace(fill bool) string {
	if fill {
		return fmt.Sprintf("crop=%d:%d", CanvasW, CanvasH)
	}
	return fmt.Sprintf("pad=%d:%d:(ow-iw)/2:(oh-ih)/2", CanvasW, CanvasH)
}

// CameraFilterCPU scales the camera to the canvas on the CPU.
func CameraFilterCPU(fill bool) string {
	if fill {
		return fmt.Sprintf("[0:v]scale=%d:%d:force_original_aspect_ratio=increase:flags=bicubic,%s,format=yuv420p[base]", CanvasW, CanvasH, cpuPlace(true))
	}
	return fmt.Sprintf("[0:v]scale=%d:%d:force_original_aspect_ratio=decrease:flags=bicubic,%s,format=yuv420p[base]", CanvasW, CanvasH, cpuPlace(false))
}

// CameraFilterHW decodes on the GPU and returns a CPU frame on the canvas.
func CameraFilterHW(s Settings) string {
	fill := s.fill()
	aspect := "decrease"
	if fill {
		aspect = "increase"
	}
	place := cpuPlace(fill)
	switch s.Backend {
	case VAAPI:
		return fmt.Sprintf("[0:v]scale_vaapi=w=%d:h=%d:mode=hq:force_original_aspect_ratio=%s:force_divisible_by=2:format=nv12,hwdownload,format=nv12,%s,format=yuv420p[base]",
			CanvasW, CanvasH, aspect, place)
	case NVENC:
		return fmt.Sprintf("[0:v]scale_cuda=w=%d:h=%d:force_original_aspect_ratio=%s:force_divisible_by=2:format=nv12,hwdownload,format=nv12,%s,format=yuv420p[base]",
			CanvasW, CanvasH, aspect, place)
	case QSV:
		if s.CamW > 0 && s.CamH > 0 {
			w, h := fitSize(s.CamW, s.CamH, fill)
			return fmt.Sprintf("[0:v]scale_qsv=w=%d:h=%d:format=nv12,hwdownload,format=nv12,%s,format=yuv420p[base]", w, h, place)
		}
		return "[0:v]hwdownload,format=nv12," + strings.TrimPrefix(CameraFilterCPU(fill), "[0:v]")
	}
	// AMF (d3d11va decode lands in system memory) and anything else
	return CameraFilterCPU(fill)
}

// CameraFilterGPU keeps the frame on the GPU from decode to the canvas
// (VAAPI only). Sizes are computed here so the letterbox offsets are exact.
func CameraFilterGPU(s Settings) string {
	cw, ch := CanvasW, CanvasH
	w, h := fitSize(s.CamW, s.CamH, s.fill())
	if w == cw && h == ch {
		return fmt.Sprintf("[0:v]scale_vaapi=w=%d:h=%d:mode=hq:format=nv12[base]", cw, ch)
	}
	if s.fill() {
		// No VAAPI crop in FFmpeg 6.1: the crop is a plain copy on the CPU
		// (no blending), then the frame goes back up for the overlays.
		return fmt.Sprintf("[0:v]scale_vaapi=w=%d:h=%d:mode=hq:format=nv12,hwdownload,format=nv12,crop=%d:%d,hwupload[base]", w, h, cw, ch)
	}
	x, y := (cw-w)/4*2, (ch-h)/4*2
	// A 16x16 tile in the far corner sets the canvas size and fill=black
	// paints the bars. The tile is cut from the camera itself so both xstack
	// inputs share its frame rate; a separate source left the output frame
	// rate unknown and h264_vaapi then starved the bitrate.
	return fmt.Sprintf("[0:v]scale_vaapi=w=%d:h=%d:mode=hq:format=nv12,split=2[camsc][camt];"+
		"[camt]scale_vaapi=w=16:h=16:format=nv12,procamp_vaapi=b=-100:c=0:s=0[corner];"+
		"[camsc][corner]xstack_vaapi=inputs=2:layout=%d_%d|%d_%d:fill=black[base]", w, h, x, y, cw-16, ch-16)
}

// graph is a filter graph being built.
type graph struct {
	chain  string
	last   string
	inputs []string
	next   int // index of the next input
	goos   string
}

func newGraph(base string, firstInput int, goos string) *graph {
	return &graph{chain: base, last: "base", next: firstInput, goos: goos}
}

// OverlayInput is the FFmpeg input for one overlay playlist.
//
// Linux and Docker read the playlist (concat, looped), which re-opens the
// picture at each entry, so a picture replaced on disk airs at the next
// entry. On Windows that cannot work: FFmpeg keeps the picture open for the
// whole entry, and Windows refuses to replace a file another program has
// open, so a scene take or a new weather card failed with "Access is
// denied". There FFmpeg reads the picture itself once a second (image2
// with -loop 1 opens it only for the moment it reads it), and the program
// replaces it in between; a take airs within about two seconds. A flashing weather warning shows its normal
// picture on Windows.
func OverlayInput(list, goos string) []string {
	if goos == "windows" {
		if img := playlistFirstFile(list); img != "" {
			// -re: read one picture a second as it is due. Without it FFmpeg
			// reads many seconds ahead and a take shows up ~15 s late.
			return []string{"-re", "-f", "image2", "-pattern_type", "none", "-loop", "1", "-framerate", "1", "-i", img}
		}
	}
	return []string{"-f", "concat", "-safe", "0", "-stream_loop", "-1", "-i", list}
}

// playlistFirstFile is the first picture a concat playlist names ("" when
// the playlist cannot be read).
func playlistFirstFile(list string) string {
	data, err := os.ReadFile(list)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "file ")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if len(rest) >= 2 && rest[0] == '\'' && rest[len(rest)-1] == '\'' {
			rest = strings.ReplaceAll(rest[1:len(rest)-1], `'\''`, "'")
		}
		return filepath.FromSlash(rest)
	}
	return ""
}

// addOverlay draws one looping playlist; gpu blends with overlay_vaapi.
func (g *graph) addOverlay(o Overlay, gpu bool) {
	g.inputs = append(g.inputs, OverlayInput(o.List, g.goos)...)
	n := g.next
	scale := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", o.W, o.H)
	if gpu {
		// VAAPI blends premultiplied alpha; PNGs are straight alpha.
		g.chain += fmt.Sprintf(";[%d:v]%s,format=rgba,premultiply=inplace=1,format=bgra,hwupload[ovr%d];[%s][ovr%d]overlay_vaapi=x=%d:y=%d:eof_action=pass:shortest=0[v%d]",
			n, scale, n, g.last, n, o.X, o.Y, n)
	} else {
		g.chain += fmt.Sprintf(";[%d:v]%s,format=rgba[ovr%d];[%s][ovr%d]overlay=%d:%d:eof_action=pass:shortest=0[v%d]",
			n, scale, n, g.last, n, o.X, o.Y, n)
	}
	g.last = fmt.Sprintf("v%d", n)
	g.next++
}

// finalStage turns the composed canvas [last] into [vfinal] at the output
// size, in the form the encoder takes. onGPU says [last] is a VAAPI surface.
func finalStage(s Settings, last string, onGPU bool) string {
	ow, oh := s.OutW, s.OutH
	switch s.Backend {
	case VAAPI:
		if onGPU {
			return fmt.Sprintf("[%s]scale_vaapi=w=%d:h=%d:mode=hq:format=nv12[vfinal]", last, ow, oh)
		}
		return fmt.Sprintf("[%s]format=nv12,hwupload,scale_vaapi=w=%d:h=%d:mode=hq[vfinal]", last, ow, oh)
	case NVENC, QSV, AMF:
		// These encoders take system-memory NV12 directly.
		if ow == CanvasW && oh == CanvasH {
			return fmt.Sprintf("[%s]format=nv12[vfinal]", last)
		}
		return fmt.Sprintf("[%s]scale=%d:%d,format=nv12[vfinal]", last, ow, oh)
	}
	return fmt.Sprintf("[%s]scale=%d:%d,format=yuv420p[vfinal]", last, ow, oh)
}

func kbps(k int) string { return fmt.Sprintf("%dk", k) }

// VideoCodec returns the YouTube encoder arguments. stillImage tunes x264
// for the BRB card.
func VideoCodec(s Settings, stillImage bool) []string {
	maxK := s.BitrateK
	if maxK <= 0 {
		maxK = 4500
	}
	bufK := maxK * 2
	vbrK := maxK * 83 / 100
	q := s.Quality
	if q <= 0 {
		q = 22
	}
	switch s.Backend {
	case VAAPI:
		// QVBR keeps detail on easy scenes instead of letting the bitrate
		// collapse; drivers without it get VBR at ~83% of the cap.
		common := []string{"-c:v", "h264_vaapi", "-profile:v", "high", "-compression_level", "1", "-bf", "2", "-g", "60"}
		if s.VAAPIQVBR {
			return append(common, "-rc_mode", "QVBR", "-global_quality", fmt.Sprint(q),
				"-b:v", kbps(maxK), "-maxrate", kbps(maxK), "-bufsize", kbps(bufK))
		}
		return append(common, "-rc_mode", "VBR", "-b:v", kbps(vbrK), "-maxrate", kbps(maxK), "-bufsize", kbps(bufK))
	case NVENC:
		return []string{"-c:v", "h264_nvenc", "-preset", "p5", "-tune", "hq", "-profile:v", "high",
			"-rc", "vbr", "-cq", fmt.Sprint(q), "-b:v", kbps(vbrK), "-maxrate", kbps(maxK), "-bufsize", kbps(bufK),
			"-bf", "2", "-g", "60"}
	case QSV:
		return []string{"-c:v", "h264_qsv", "-preset", "slower", "-profile:v", "high",
			"-b:v", kbps(vbrK), "-maxrate", kbps(maxK), "-bufsize", kbps(bufK), "-bf", "2", "-g", "60"}
	case AMF:
		return []string{"-c:v", "h264_amf", "-usage", "transcoding", "-quality", "quality", "-profile:v", "high",
			"-rc", "vbr_peak", "-b:v", kbps(vbrK), "-maxrate", kbps(maxK), "-bufsize", kbps(bufK), "-g", "60"}
	}
	preset := s.SoftwarePreset
	if preset == "" {
		preset = "faster"
	}
	if stillImage {
		return []string{"-c:v", "libx264", "-preset", preset, "-tune", "stillimage",
			"-b:v", kbps(maxK), "-maxrate", kbps(maxK), "-bufsize", "9000k", "-g", "60"}
	}
	crf := s.SoftwareCRF
	if crf <= 0 {
		crf = 23
	}
	return []string{"-c:v", "libx264", "-preset", preset, "-crf", fmt.Sprint(crf),
		"-b:v", kbps(maxK), "-maxrate", kbps(maxK), "-bufsize", "9000k", "-g", "60"}
}

// KeyframeArgs force a keyframe every KeyframeSeconds whatever the camera's
// frame rate (YouTube wants 2 s; -g alone drifts with a slow camera).
func KeyframeArgs(s Settings) []string {
	if s.KeyframeSeconds <= 0 {
		return nil
	}
	return []string{"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", s.KeyframeSeconds)}
}

func head() []string {
	// Progress goes to stdout, where the supervisor reads it.
	return []string{"-hide_banner", "-loglevel", "warning", "-nostats"}
}

// audioInputs returns extra inputs and the -map for audio. next is the
// index the first extra input gets.
func audioInputs(j Job, next int) (inputs, maps []string, stereo bool) {
	switch j.Audio {
	case AudioUnmuted:
		return nil, []string{"-map", "0:a?"}, true
	case AudioMusic:
		return []string{"-stream_loop", "-1", "-f", "concat", "-safe", "0", "-i", j.Music},
			[]string{"-map", fmt.Sprintf("%d:a", next)}, true
	}
	return []string{"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=44100"},
		[]string{"-map", fmt.Sprintf("%d:a", next)}, false
}

func outputArgs(o Output) []string {
	a := []string{"-progress", "pipe:1"}
	a = append(a, o.Extra...)
	return append(a, "-f", o.Format, o.Target)
}

// CameraArgs is the direct-to-YouTube encoder: camera plus overlays.
func CameraArgs(j Job) []string {
	s := j.Settings
	gpu := s.Backend == VAAPI && s.Composite == CompositeGPU
	var base string
	switch {
	case gpu:
		base = CameraFilterGPU(s)
	case s.Composite == CompositeHWDec && s.Backend.IsHardware():
		base = CameraFilterHW(s)
	default:
		base = CameraFilterCPU(s.fill())
	}
	g := newGraph(base, 1, s.goos())
	for _, o := range j.Overlays {
		g.addOverlay(o, gpu)
	}
	args := head()
	args = append(args, hwInit(s)...)
	if s.Composite != CompositeCPU && s.Backend.IsHardware() {
		args = append(args, hwDecodeArgs(s)...)
	}
	args = append(args, RTSPInput()...)
	args = append(args, "-i", j.Camera)
	args = append(args, g.inputs...)
	ain, amap, stereo := audioInputs(j, g.next)
	args = append(args, ain...)
	args = append(args, "-filter_complex", g.chain+";"+finalStage(s, g.last, gpu), "-map", "[vfinal]")
	args = append(args, amap...)
	args = append(args, VideoCodec(s, false)...)
	args = append(args, KeyframeArgs(s)...)
	args = append(args, "-c:a", "aac", "-b:a", "128k")
	if stereo {
		args = append(args, "-ac", "2")
	}
	return append(args, outputArgs(j.Output)...)
}

// FallbackArgs is the "We'll Be Right Back" encoder: a still image plus the
// same overlays, silent audio. It never decodes on the GPU.
func FallbackArgs(j Job, image string) []string {
	s := j.Settings
	g := newGraph(CameraFilterCPU(s.fill()), 1, s.goos())
	for _, o := range j.Overlays {
		g.addOverlay(o, false)
	}
	args := head()
	args = append(args, hwInit(s)...)
	args = append(args, "-loop", "1", "-re", "-i", image)
	args = append(args, g.inputs...)
	args = append(args, "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=44100")
	args = append(args, "-filter_complex", g.chain+";"+finalStage(s, g.last, false),
		"-map", "[vfinal]", "-map", fmt.Sprintf("%d:a", g.next))
	args = append(args, VideoCodec(s, true)...)
	args = append(args, KeyframeArgs(s)...)
	args = append(args, "-c:a", "aac", "-b:a", "128k")
	return append(args, outputArgs(j.Output)...)
}

// CompositorArgs is the local-preview leg (ENABLE_LOCAL_STREAM): camera plus
// overlays published to MediaMTX; the restreamer then sends that to YouTube.
func CompositorArgs(j Job, localURL string) []string {
	s := j.Settings
	gpu := s.Backend == VAAPI && s.Composite == CompositeGPU
	var base string
	switch {
	case gpu:
		base = CameraFilterGPU(s)
	case s.Composite == CompositeHWDec && s.Backend.IsHardware():
		base = CameraFilterHW(s)
	default:
		base = CameraFilterCPU(s.fill())
	}
	g := newGraph(base, 1, s.goos())
	for _, o := range j.Overlays {
		g.addOverlay(o, gpu)
	}
	var final string
	switch {
	case gpu:
		final = fmt.Sprintf("[%s]null[vfinal]", g.last)
	case s.Backend == VAAPI:
		final = fmt.Sprintf("[%s]format=nv12[soft_final];[soft_final]hwupload[vfinal]", g.last)
	case s.Backend == X264:
		final = fmt.Sprintf("[%s]format=yuv420p[vfinal]", g.last)
	default:
		final = fmt.Sprintf("[%s]format=nv12[vfinal]", g.last)
	}
	fps := s.LocalFPS
	if fps <= 0 {
		fps = 30
	}
	br := s.LocalBitrate
	if br == "" {
		br = "14M"
	}
	args := head()
	args = append(args, hwInit(s)...)
	if s.Composite != CompositeCPU && s.Backend.IsHardware() {
		args = append(args, hwDecodeArgs(s)...)
	}
	args = append(args, RTSPInput()...)
	args = append(args, "-i", j.Camera)
	args = append(args, g.inputs...)
	args = append(args, "-filter_complex", g.chain+";"+final, "-map", "[vfinal]", "-map", "0:a?")
	if s.Backend == X264 {
		args = append(args, "-c:v", "libx264", "-preset", orStr(s.SoftwarePreset, "faster"), "-crf", fmt.Sprint(orInt(s.SoftwareCRF, 23)))
	} else {
		args = append(args, "-c:v", s.Backend.Encoder())
	}
	args = append(args, "-b:v", br, "-maxrate", br, "-bufsize", "28M", "-r", fmt.Sprint(fps), "-g", fmt.Sprint(fps*2))
	return append(args, "-c:a", "copy", "-f", "rtsp", "-rtsp_transport", "tcp", localURL)
}

// RestreamerArgs reads the composed local stream and sends it to YouTube.
func RestreamerArgs(j Job, localURL string, hwDecode bool) []string {
	s := j.Settings
	args := head()
	args = append(args, hwInit(s)...)
	var vf string
	switch {
	case s.Backend == VAAPI && hwDecode:
		args = append(args, hwDecodeArgs(s)...)
		vf = fmt.Sprintf("scale_vaapi=w=%d:h=%d:mode=hq:format=nv12", s.OutW, s.OutH)
	case s.Backend == VAAPI:
		vf = fmt.Sprintf("scale=%d:%d,format=nv12,hwupload", s.OutW, s.OutH)
	case s.Backend == X264:
		vf = fmt.Sprintf("scale=%d:%d", s.OutW, s.OutH)
	default:
		if hwDecode {
			if s.Backend == AMF {
				args = append(args, "-hwaccel", "d3d11va")
			} else {
				args = append(args, "-hwaccel", "auto")
			}
		}
		vf = fmt.Sprintf("scale=%d:%d,format=nv12", s.OutW, s.OutH)
	}
	args = append(args, "-rtsp_transport", "tcp", "-i", localURL)
	var amap []string
	stereo := true
	switch j.Audio {
	case AudioUnmuted:
		amap = []string{"-map", "0:v:0", "-map", "0:a:0?"}
	case AudioMusic:
		args = append(args, "-stream_loop", "-1", "-f", "concat", "-safe", "0", "-i", j.Music)
		amap = []string{"-map", "0:v:0", "-map", "1:a"}
	default:
		args = append(args, "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=44100")
		amap = []string{"-map", "0:v:0", "-map", "1:a:0"}
		stereo = false
	}
	args = append(args, "-vf", vf)
	args = append(args, amap...)
	args = append(args, VideoCodec(s, false)...)
	args = append(args, KeyframeArgs(s)...)
	args = append(args, "-c:a", "aac", "-b:a", "128k")
	if stereo {
		args = append(args, "-ac", "2")
	}
	return append(args, outputArgs(j.Output)...)
}

func orStr(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func orInt(v, d int) int {
	if v <= 0 {
		return d
	}
	return v
}

// ProbeArgs runs the exact camera chain a mode would use for 40 frames into
// the backend's encoder and discards the output. The caller checks the exit
// code and that the output stream line names a frame rate ("NN fps"):
// without one the encoder's rate control budgets for the wrong rate.
func ProbeArgs(j Job) []string {
	s := j.Settings
	gpu := s.Backend == VAAPI && s.Composite == CompositeGPU
	var base string
	switch {
	case gpu:
		base = CameraFilterGPU(s)
	case s.Composite == CompositeHWDec:
		base = CameraFilterHW(s)
	default:
		base = CameraFilterCPU(s.fill())
	}
	g := newGraph(base, 1, s.goos())
	if gpu {
		for _, o := range j.Overlays {
			g.addOverlay(o, true)
		}
	}
	var out string
	switch {
	case gpu:
		out = fmt.Sprintf("[%s]null[out]", g.last)
	case s.Backend == VAAPI:
		out = fmt.Sprintf("[%s]format=nv12,hwupload[out]", g.last)
	default:
		out = fmt.Sprintf("[%s]format=nv12[out]", g.last)
	}
	args := []string{"-hide_banner", "-v", "info", "-nostdin"}
	args = append(args, hwInit(s)...)
	if s.Composite != CompositeCPU {
		args = append(args, hwDecodeArgs(s)...)
	}
	args = append(args, RTSPInput()...)
	args = append(args, "-i", j.Camera)
	args = append(args, g.inputs...)
	args = append(args, "-an", "-frames:v", "40", "-filter_complex", g.chain+";"+out, "-map", "[out]",
		"-c:v", s.Backend.Encoder(), "-f", "null", "-")
	return args
}

// EncoderTestArgs checks that a backend can encode at all (driver present,
// device usable) with one second of a synthetic picture.
func EncoderTestArgs(s Settings) []string {
	args := []string{"-hide_banner", "-v", "error", "-nostdin"}
	args = append(args, hwInit(s)...)
	args = append(args, "-f", "lavfi", "-i", "testsrc2=s=1280x720:r=30", "-t", "1")
	switch s.Backend {
	case VAAPI:
		args = append(args, "-vf", "format=nv12,hwupload")
	case X264:
		args = append(args, "-vf", "format=yuv420p")
	default:
		args = append(args, "-vf", "format=nv12")
	}
	return append(args, "-c:v", s.Backend.Encoder(), "-f", "null", "-")
}

// VAAPIQVBRTestArgs checks whether the VAAPI driver accepts QVBR.
func VAAPIQVBRTestArgs(s Settings) []string {
	s.Backend, s.VAAPIQVBR = VAAPI, true
	args := []string{"-hide_banner", "-v", "error", "-nostdin"}
	args = append(args, hwInit(s)...)
	args = append(args, "-f", "lavfi", "-i", "testsrc2=s=1280x720:r=20", "-t", "1", "-vf", "format=nv12,hwupload")
	args = append(args, VideoCodec(s, false)...)
	return append(args, "-f", "null", "-")
}

// ProbeHasFrameRate reports whether FFmpeg's log shows an output video
// stream with a known frame rate.
func ProbeHasFrameRate(log string) bool {
	i := strings.Index(log, "Output #0")
	if i < 0 {
		return false
	}
	for _, line := range strings.Split(log[i:], "\n") {
		if strings.Contains(line, "Stream #0:0") && strings.Contains(line, "Video: h264") {
			fields := strings.Fields(line)
			for k := 1; k < len(fields); k++ {
				if strings.TrimRight(fields[k], ",") == "fps" && isNumber(fields[k-1]) {
					return true
				}
			}
		}
	}
	return false
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	dot := false
	for _, r := range s {
		switch {
		case r == '.' && !dot:
			dot = true
		case r < '0' || r > '9':
			return false
		}
	}
	return true
}
